package monitor

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/dedupe"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/judge"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

type deliveryCounters struct {
	sentMessages          int
	sentVariants          int
	duplicateGroups       int
	groupedJobs           int
	alreadySeen           int
	languageSkips         int
	keywordSkips          int
	grayZoneAllowed       int
	grayZoneSkips         int
	blacklistSkips        int
	blacklistKeywordSkips int
	blacklistOriginSkips  int
	sendFailures          int
	roleAlertsSent        int
	roleAlertsFailed      int
}

func (m *Monitor) enqueueResults(config store.GuildMonitorConfig, jobs []job.Job) {
	if len(jobs) == 0 {
		return
	}
	ctx := m.rootContext(context.Background())
	m.mu.Lock()
	m.pending[config.GuildID] = append(m.pending[config.GuildID], jobs...)
	m.pendingConfigs[config.GuildID] = config
	if taskRunning(m.flushTasks[config.GuildID]) {
		m.mu.Unlock()
		return
	}
	taskCtx, cancel := context.WithCancel(ctx)
	state := &taskState{done: make(chan struct{})}
	m.flushTasks[config.GuildID] = state
	m.mu.Unlock()
	go func() {
		defer close(state.done)
		defer cancel()
		m.flushLoop(taskCtx, config.GuildID, state)
	}()
}

func (m *Monitor) flushLoop(ctx context.Context, guildID int64, state *taskState) {
	for {
		if err := m.sleeper.Sleep(ctx, m.coalesce); err != nil {
			m.finishFlushTask(guildID, state)
			return
		}
		config, jobs, ok := m.drainPending(guildID)
		if !ok || len(jobs) == 0 {
			m.mu.Lock()
			if len(m.pending[guildID]) > 0 {
				m.mu.Unlock()
				continue
			}
			delete(m.pendingConfigs, guildID)
			if m.flushTasks[guildID] == state {
				delete(m.flushTasks, guildID)
			}
			m.mu.Unlock()
			return
		}
		if err := m.flushGuild(ctx, config, jobs); err != nil {
			m.log.Error(fmt.Sprintf(
				"Guild %d failed while delivering notifications: %v", guildID, err,
			))
		}
	}
}

func (m *Monitor) finishFlushTask(guildID int64, state *taskState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.flushTasks[guildID] == state {
		delete(m.flushTasks, guildID)
	}
}

func (m *Monitor) drainPending(guildID int64) (store.GuildMonitorConfig, []job.Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	config, hasConfig := m.pendingConfigs[guildID]
	jobs := m.pending[guildID]
	delete(m.pending, guildID)
	delete(m.pendingConfigs, guildID)
	return config, jobs, hasConfig
}

func (m *Monitor) flushGuild(
	ctx context.Context, config store.GuildMonitorConfig, pending []job.Job,
) error {
	if err := m.flushSem.acquire(ctx); err != nil {
		return fmt.Errorf("acquire delivery slot: %w", err)
	}
	defer m.flushSem.release()
	return m.deliver(ctx, config, pending)
}

type preparedGroup struct {
	group        []job.Job
	label        string
	match        matching.MatchResult
	languageNote string
	gray         bool
	deliver      bool
}

func jobVerdictKey(source, jobID string) string {
	return source + "\x00" + jobID
}

func (m *Monitor) deliver(
	ctx context.Context, config store.GuildMonitorConfig, pending []job.Job,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if config.ChannelID == nil {
		return nil
	}
	normalAvailable, err := m.resolveChannel(ctx, config.GuildID, *config.ChannelID)
	normalChannelID := ""
	if err == nil && normalAvailable {
		normalChannelID = strconv.FormatInt(*config.ChannelID, 10)
	} else {
		m.log.Warn(fmt.Sprintf(
			"Configured channel %s is unavailable", channelLabel(*config.ChannelID),
		))
	}
	roleAlerts, roleChannel := m.roleAlertContext(ctx, config.GuildID)

	unique := make(map[jobKey]job.Job, len(pending))
	order := make([]jobKey, 0, len(pending))
	scrapedBySource := make(map[string]int)
	sourceOrder := make([]string, 0)
	for _, record := range pending {
		key := jobKey{source: record.Source, id: record.ID}
		if _, exists := unique[key]; !exists {
			order = append(order, key)
		}
		unique[key] = record
		if scrapedBySource[record.Source] == 0 {
			sourceOrder = append(sourceOrder, record.Source)
		}
		scrapedBySource[record.Source]++
	}
	records := make([]job.Job, 0, len(order))
	for _, key := range order {
		records = append(records, unique[key])
	}
	groups := dedupe.GroupJobs(records)
	var counters deliveryCounters
	sentBySource := make(map[string]int)
	sentOrder := make([]string, 0)
	rules, summary := m.keywordRulesAndSummary(ctx, config)

	plans := make([]*preparedGroup, 0, len(groups))
	grayPlans := make([]*preparedGroup, 0)
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		label := groupLabel(group)
		if company, blocked := blockedCompany(group, config.BlacklistedCompanies); blocked {
			counters.blacklistSkips += len(group)
			m.log.Info(fmt.Sprintf(
				"Skipping blacklisted company %s for job group [%s] in guild %d",
				company, label, config.GuildID,
			))
			continue
		}
		if hit, blocked := m.blockedKeyword(group, config.BlacklistedKeywords); blocked {
			counters.blacklistKeywordSkips += len(group)
			m.log.Info(fmt.Sprintf(
				"Skipping blacklisted keyword %s in title %s for job group [%s] in guild %d",
				repr(hit.keyword), repr(hit.job.Title), label, config.GuildID,
			))
			continue
		}
		allowed := group
		if len(config.BlacklistedOrigins) > 0 {
			allowed = make([]job.Job, 0, len(group))
			for _, record := range group {
				if matching.MatchesOriginBlacklist(record.Origin, config.BlacklistedOrigins) {
					counters.blacklistOriginSkips++
					m.log.Info(fmt.Sprintf(
						"Skipping blacklisted origin %s for job %s:%s in guild %d",
						repr(record.Origin), record.Source, record.ID, config.GuildID,
					))
					continue
				}
				allowed = append(allowed, record)
			}
			if len(allowed) == 0 {
				continue
			}
		}
		label = groupLabel(allowed)
		if len(allowed) > 1 {
			counters.duplicateGroups++
			counters.groupedJobs += len(allowed)
			m.log.Info(fmt.Sprintf(
				"Duplicate group detected for guild %d: %s", config.GuildID, label,
			))
		}
		if !anyMatchesLanguage(m.matcher, allowed, config.Languages) {
			counters.languageSkips += len(allowed)
			m.log.Info(fmt.Sprintf(
				"Skipping language-mismatched job group [%s] (%s) for guild %d",
				label, repr(allowed[0].Title), config.GuildID,
			))
			continue
		}
		languageNote := ""
		if len(config.Languages) > 0 {
			languageNote = groupLanguageDetected(m.matcher, allowed, config.Languages)
			m.log.Debug(fmt.Sprintf(
				"Guild %d job group [%s] (%s) passed language filter (languages=%s detected=%s)",
				config.GuildID, label, repr(allowed[0].Title),
				strings.Join(config.Languages, ","), languageNote,
			))
		}
		groupMatch := bestKeywordMatch(m.matcher, allowed, config.Keywords, rules)
		switch groupMatch.Zone {
		case matching.ZoneGreen:
			plans = append(plans, &preparedGroup{
				group:        allowed,
				label:        label,
				match:        groupMatch,
				languageNote: languageNote,
				deliver:      true,
			})
		case matching.ZoneGray:
			plan := &preparedGroup{
				group:        allowed,
				label:        label,
				match:        groupMatch,
				languageNote: languageNote,
				gray:         true,
			}
			plans = append(plans, plan)
			grayPlans = append(grayPlans, plan)
		default:
			counters.keywordSkips += len(allowed)
			m.log.Info(fmt.Sprintf(
				"Skipping non-matching job group [%s] (%s) for guild %d reason=%s",
				label, repr(allowed[0].Title), config.GuildID, repr(groupMatch.Reason),
			))
		}
	}

	// Evaluate every gray-zone group of this flush once so the judge can batch
	// them into as few LLM requests as possible.
	verdictsByKey := make(map[string]judge.Verdict)
	if m.judgeMode != judge.ModeOff && len(grayPlans) > 0 && m.judge != nil {
		judgeRules := rules
		if len(judgeRules) == 0 {
			judgeRules = defaultJudgeRules(m.matcher, config.Keywords)
		}
		candidates := make([]judge.GrayJob, 0, len(grayPlans))
		for _, plan := range grayPlans {
			candidates = append(candidates, judge.GrayJob{
				Job:   plan.group[0],
				Match: plan.match,
			})
		}
		verdicts, judgeErr := m.judge.EvaluateGrayBatch(
			ctx, config.GuildID, summary, judgeRules, candidates,
		)
		if judgeErr != nil {
			m.log.Warn(fmt.Sprintf(
				"Relevance judge failed for guild %d; falling back to deterministic gray-zone policy: %v",
				config.GuildID, judgeErr,
			))
		}
		for _, verdict := range verdicts {
			verdictsByKey[jobVerdictKey(verdict.Source, verdict.JobID)] = verdict
		}
	}
	for _, plan := range grayPlans {
		plan.deliver = m.decideGrayZone(&counters, config.GuildID, plan, verdictsByKey)
	}

	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !plan.deliver {
			continue
		}
		allowed := plan.group
		groupMatch := plan.match
		languageNote := plan.languageNote

		roleTargets, err := m.roleDeliveries(
			ctx, config.GuildID, roleAlerts, roleChannel, normalChannelID, allowed,
		)
		if err != nil {
			return err
		}
		if normalChannelID == "" && len(roleTargets) == 0 {
			continue
		}

		fresh := make([]job.Job, 0, len(allowed))
		for _, record := range allowed {
			inserted, err := m.store.MarkNotified(
				ctx, config.GuildID, record.ID, record.Source,
			)
			if err != nil {
				return fmt.Errorf("mark notified %s:%s: %w", record.Source, record.ID, err)
			}
			if inserted {
				fresh = append(fresh, record)
			} else {
				counters.alreadySeen++
			}
		}
		if len(fresh) == 0 {
			continue
		}

		if normalChannelID != "" {
			sent, err := m.sender.SendJobsForGuild(ctx, config.GuildID, normalChannelID, fresh)
			if err != nil {
				return fmt.Errorf("send jobs: %w", err)
			}
			if sent {
				counters.sentMessages++
				counters.sentVariants += len(fresh)
				for _, record := range fresh {
					if sentBySource[record.Source] == 0 {
						sentOrder = append(sentOrder, record.Source)
					}
					sentBySource[record.Source]++
				}
				m.log.Info(fmt.Sprintf(
					"Sent job group [%s] (%s) at %s to guild %d %s",
					groupLabel(fresh), repr(fresh[0].Title), repr(fresh[0].Company),
					config.GuildID, deliveryDetails(groupMatch, languageNote),
				))
				if err := m.sleeper.Sleep(ctx, m.sendPause); err != nil {
					return fmt.Errorf("pause after send: %w", err)
				}
			} else {
				counters.sendFailures += len(fresh)
				for _, record := range fresh {
					if err := m.store.RemoveNotified(
						ctx, config.GuildID, record.ID, record.Source,
					); err != nil {
						return fmt.Errorf("roll back notified %s:%s: %w", record.Source, record.ID, err)
					}
				}
				continue
			}
		}

		for _, target := range groupRoleTargets(roleTargets) {
			sent, err := m.sender.SendRoleJobsForGuild(
				ctx, config.GuildID, target.roleIDs, target.channelID, fresh,
			)
			if err != nil {
				return fmt.Errorf("send role alert: %w", err)
			}
			if !sent {
				counters.roleAlertsFailed += len(target.roleIDs)
				m.log.Warn(fmt.Sprintf(
					"Could not send role alert for roles %s in guild %d",
					formatRoleIDs(target.roleIDs), config.GuildID,
				))
				continue
			}
			counters.roleAlertsSent += len(target.roleIDs)
			roleDetails := formatRoleMatches(target)
			if languageNote != "" {
				roleDetails += " language=" + languageNote
			}
			m.log.Info(fmt.Sprintf(
				"Sent role alert for roles %s to guild %d at %s %s",
				formatRoleIDs(target.roleIDs), config.GuildID, target.channelID, roleDetails,
			))
			if err := m.sleeper.Sleep(ctx, m.sendPause); err != nil {
				return fmt.Errorf("pause after role alert: %w", err)
			}
		}
	}

	m.log.Info(fmt.Sprintf(
		"Guild %d flush finished: portals=%s sent_by_source=%s unique=%d "+
			"sent_messages=%d sent_variants=%d duplicate_groups=%d grouped_jobs=%d "+
			"already_seen=%d language_skips=%d keyword_skips=%d gray_zone_allowed=%d "+
			"gray_zone_skips=%d blacklist_skips=%d "+
			"blacklist_keyword_skips=%d blacklist_origin_skips=%d send_failures=%d "+
			"role_alerts_sent=%d role_alerts_failed=%d",
		config.GuildID, joinCounts(scrapedBySource, sourceOrder),
		joinCounts(sentBySource, sentOrder), len(unique),
		counters.sentMessages, counters.sentVariants, counters.duplicateGroups,
		counters.groupedJobs, counters.alreadySeen, counters.languageSkips,
		counters.keywordSkips, counters.grayZoneAllowed, counters.grayZoneSkips,
		counters.blacklistSkips, counters.blacklistKeywordSkips,
		counters.blacklistOriginSkips, counters.sendFailures,
		counters.roleAlertsSent, counters.roleAlertsFailed,
	))
	return nil
}

// decideGrayZone applies the configured relevance judge mode to one gray-zone
// group and records the decision counters/logs.
func (m *Monitor) decideGrayZone(
	counters *deliveryCounters,
	guildID int64,
	plan *preparedGroup,
	verdicts map[string]judge.Verdict,
) bool {
	record := plan.group[0]
	verdict, hasVerdict := verdicts[jobVerdictKey(record.Source, record.ID)]
	if m.judgeMode == judge.ModeShadow && hasVerdict {
		m.log.Info(fmt.Sprintf(
			"Shadow judge verdict for job group [%s] (%s) for guild %d job=%s:%s "+
				"relevant=%t confidence=%.2f reason=%s from_cache=%t provider=%s",
			plan.label, repr(record.Title), guildID, record.Source, record.ID,
			verdict.Relevant, verdict.Confidence,
			repr(truncateLogRunes(verdict.Reason, maxLogSnippetRunes)),
			verdict.FromCache, repr(verdict.Provider),
		))
	}
	if m.judgeMode == judge.ModeEnforce && hasVerdict {
		judgeDetails := fmt.Sprintf(
			"judge_relevant=%t judge_confidence=%.2f judge_reason=%s judge_from_cache=%t judge_provider=%s",
			verdict.Relevant, verdict.Confidence,
			repr(truncateLogRunes(verdict.Reason, maxLogSnippetRunes)),
			verdict.FromCache, repr(verdict.Provider),
		)
		if verdict.Relevant {
			counters.grayZoneAllowed += len(plan.group)
			m.log.Info(fmt.Sprintf(
				"Allowing gray-zone job group [%s] (%s) for guild %d %s reason=%s %s",
				plan.label, repr(record.Title), guildID, formatMatchFields(plan.match),
				repr(plan.match.Reason), judgeDetails,
			))
			return true
		}
		counters.grayZoneSkips += len(plan.group)
		m.log.Info(fmt.Sprintf(
			"Skipping gray-zone job group [%s] (%s) for guild %d %s reason=%s %s",
			plan.label, repr(record.Title), guildID, formatMatchFields(plan.match),
			repr(plan.match.Reason), judgeDetails,
		))
		return false
	}
	if m.grayZoneAction == GrayZoneSkip {
		counters.grayZoneSkips += len(plan.group)
		m.log.Info(fmt.Sprintf(
			"Skipping gray-zone job group [%s] (%s) for guild %d %s reason=%s",
			plan.label, repr(record.Title), guildID, formatMatchFields(plan.match),
			repr(plan.match.Reason),
		))
		return false
	}
	counters.grayZoneAllowed += len(plan.group)
	m.log.Info(fmt.Sprintf(
		"Allowing gray-zone job group [%s] (%s) for guild %d %s reason=%s",
		plan.label, repr(record.Title), guildID, formatMatchFields(plan.match),
		repr(plan.match.Reason),
	))
	return true
}

// keywordRulesAndSummary resolves the profiler rules and summary for a guild.
// Without a profiler (or without keywords) it returns nil rules and an empty
// summary so the matcher falls back to its default Go heuristic rules.
func (m *Monitor) keywordRulesAndSummary(
	ctx context.Context, config store.GuildMonitorConfig,
) ([]matching.KeywordRule, string) {
	if m.profiler == nil || len(config.Keywords) == 0 {
		return nil, ""
	}
	rules, summary := m.profiler.BuildRules(ctx, config.GuildID, config.Keywords)
	return rules, summary
}

// defaultJudgeRules derives base Go heuristic rules for the judge prompt when
// no profiler rules are available.
func defaultJudgeRules(
	matcher *matching.Matcher, keywords []string,
) []matching.KeywordRule {
	rules := make([]matching.KeywordRule, 0, len(keywords))
	for _, keyword := range keywords {
		if strings.TrimSpace(keyword) == "" {
			continue
		}
		rules = append(rules, matcher.DefaultKeywordRule(keyword))
	}
	return rules
}

type roleDelivery struct {
	roleID    int64
	channelID string
	match     matching.MatchResult
}

type roleDeliveryGroup struct {
	channelID string
	roleIDs   []int64
	matches   []matching.MatchResult
}

func groupRoleTargets(targets []roleDelivery) []roleDeliveryGroup {
	if len(targets) == 0 {
		return nil
	}
	groups := make([]roleDeliveryGroup, 0, len(targets))
	indexByChannel := make(map[string]int, len(targets))
	for _, target := range targets {
		index, ok := indexByChannel[target.channelID]
		if !ok {
			indexByChannel[target.channelID] = len(groups)
			groups = append(groups, roleDeliveryGroup{
				channelID: target.channelID,
				roleIDs:   []int64{target.roleID},
				matches:   []matching.MatchResult{target.match},
			})
			continue
		}
		groups[index].roleIDs = append(groups[index].roleIDs, target.roleID)
		groups[index].matches = append(groups[index].matches, target.match)
	}
	return groups
}

func formatRoleIDs(roleIDs []int64) string {
	parts := make([]string, 0, len(roleIDs))
	for _, roleID := range roleIDs {
		parts = append(parts, strconv.FormatInt(roleID, 10))
	}
	return strings.Join(parts, ",")
}

func (m *Monitor) roleAlertContext(
	ctx context.Context, guildID int64,
) ([]store.RoleAlert, *int64) {
	enabled, err := m.store.IsExperimentalEnabled(ctx, guildID)
	if err != nil {
		m.log.Warn(fmt.Sprintf(
			"Could not read experimental mode for guild %d: %v", guildID, err,
		))
		return nil, nil
	}
	if !enabled {
		return nil, nil
	}
	alerts, err := m.store.GetRoleAlerts(ctx, guildID)
	if err != nil {
		m.log.Warn(fmt.Sprintf(
			"Could not read role alerts for guild %d: %v", guildID, err,
		))
		return nil, nil
	}
	dedicated, err := m.store.GetRoleAlertChannel(ctx, guildID)
	if err != nil {
		m.log.Warn(fmt.Sprintf(
			"Could not read role alert channel for guild %d: %v", guildID, err,
		))
		return alerts, nil
	}
	return alerts, dedicated
}

type roleNameResolver interface {
	RoleName(ctx context.Context, guildID, roleID int64) (string, error)
}

func (m *Monitor) roleName(ctx context.Context, guildID, roleID int64) string {
	if resolver, ok := m.roles.(roleNameResolver); ok {
		name, err := resolver.RoleName(ctx, guildID, roleID)
		if err == nil {
			return name
		}
		m.log.Warn(fmt.Sprintf(
			"Could not resolve name for role %d in guild %d: %v", roleID, guildID, err,
		))
	}
	return ""
}

func (m *Monitor) roleDeliveries(
	ctx context.Context,
	guildID int64,
	alerts []store.RoleAlert,
	dedicated *int64,
	normalChannelID string,
	jobs []job.Job,
) ([]roleDelivery, error) {
	if len(alerts) == 0 {
		return nil, nil
	}
	targets := make([]roleDelivery, 0, len(alerts))
	availableChannels := make(map[string]bool)
	for _, alert := range alerts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !alert.Active || len(alert.Keywords) == 0 {
			continue
		}
		if m.roles != nil {
			exists, err := m.roles.RoleExists(ctx, guildID, alert.RoleID)
			if err != nil {
				m.log.Warn(fmt.Sprintf(
					"Could not resolve role %d in guild %d: %v", alert.RoleID, guildID, err,
				))
				continue
			}
			if !exists {
				if err := m.store.DeactivateRoleAlert(ctx, guildID, alert.RoleID); err != nil {
					m.log.Warn(fmt.Sprintf(
						"Could not deactivate missing role %d in guild %d: %v",
						alert.RoleID, guildID, err,
					))
				}
				m.log.Info(fmt.Sprintf(
					"Deactivated missing role %d in guild %d", alert.RoleID, guildID,
				))
				continue
			}
		}
		roleName := m.roleName(ctx, guildID, alert.RoleID)
		match := bestRoleAlertMatch(m.matcher, jobs, alert.Keywords, roleName)
		switch match.Zone {
		case matching.ZoneGreen:
		case matching.ZoneGray:
			if m.grayZoneAction == GrayZoneSkip {
				m.log.Debug(fmt.Sprintf(
					"Skipping gray-zone role alert for role %d in guild %d %s reason=%s",
					alert.RoleID, guildID, formatMatchFields(match), repr(match.Reason),
				))
				continue
			}
			m.log.Debug(fmt.Sprintf(
				"Allowing gray-zone role alert for role %d in guild %d %s reason=%s",
				alert.RoleID, guildID, formatMatchFields(match), repr(match.Reason),
			))
		default:
			m.log.Debug(fmt.Sprintf(
				"Skipping role alert for role %d in guild %d reason=%s",
				alert.RoleID, guildID, repr(match.Reason),
			))
			continue
		}

		channelID := normalChannelID
		if dedicated != nil {
			channelID = strconv.FormatInt(*dedicated, 10)
			available, cached := availableChannels[channelID]
			if !cached {
				resolved, resolveErr := m.resolveChannel(ctx, guildID, *dedicated)
				if resolveErr != nil {
					m.log.Warn(fmt.Sprintf(
						"Role alert channel %s is unavailable: %v", channelLabel(*dedicated), resolveErr,
					))
					resolved = false
				}
				available = resolved
				availableChannels[channelID] = available
			}
			if !available {
				continue
			}
		}
		if channelID == "" {
			continue
		}
		targets = append(targets, roleDelivery{
			roleID:    alert.RoleID,
			channelID: channelID,
			match:     match,
		})
	}
	return targets, nil
}

func groupLabel(jobs []job.Job) string {
	parts := make([]string, 0, len(jobs))
	for _, record := range jobs {
		parts = append(parts, record.Source+":"+record.ID)
	}
	return strings.Join(parts, ", ")
}

func blockedCompany(jobs []job.Job, blocked []string) (string, bool) {
	for _, record := range jobs {
		if matching.MatchesCompanyBlacklist(record.Company, blocked) {
			return record.Company, true
		}
	}
	return "", false
}

type keywordHit struct {
	job     job.Job
	keyword string
}

func (m *Monitor) blockedKeyword(jobs []job.Job, blocked []string) (keywordHit, bool) {
	for _, record := range jobs {
		if hit := m.matcher.MatchesBlacklistedKeyword(record, blocked); hit != "" {
			return keywordHit{job: record, keyword: hit}, true
		}
	}
	return keywordHit{}, false
}

func anyMatchesLanguage(
	matcher *matching.Matcher, jobs []job.Job, languages []string,
) bool {
	for _, record := range jobs {
		if matcher.MatchesLanguage(record, languages) {
			return true
		}
	}
	return false
}

func zoneRank(zone matching.MatchZone) int {
	switch zone {
	case matching.ZoneGreen:
		return 2
	case matching.ZoneGray:
		return 1
	default:
		return 0
	}
}

// bestKeywordMatch evaluates every job in the group and returns the strongest
// match by zone (ZoneGreen > ZoneGray > ZoneRed), preserving first-seen order
// within the same zone. When rules are supplied (from the keyword profiler)
// they replace the matcher's default heuristic rules.
func bestKeywordMatch(
	matcher *matching.Matcher, jobs []job.Job, keywords []string, rules []matching.KeywordRule,
) matching.MatchResult {
	best := matching.MatchResult{Zone: matching.ZoneRed, Reason: "no keyword match"}
	hasResult := false
	for _, record := range jobs {
		result := evaluateKeywordMatch(matcher, record, keywords, rules)
		if result.Zone == matching.ZoneGreen {
			return result
		}
		if !hasResult || zoneRank(result.Zone) > zoneRank(best.Zone) {
			best = result
			hasResult = true
		}
	}
	return best
}

// evaluateKeywordMatch evaluates one job with the profiler rules when
// available, falling back to the matcher's default heuristic keywords.
func evaluateKeywordMatch(
	matcher *matching.Matcher, record job.Job, keywords []string, rules []matching.KeywordRule,
) matching.MatchResult {
	if len(rules) > 0 {
		return matcher.EvaluateKeywordsWithRules(record, rules)
	}
	return matcher.EvaluateKeywords(record, keywords)
}

// bestRoleAlertMatch evaluates a role alert across the group and returns the
// strongest match by zone (ZoneGreen > ZoneGray > ZoneRed).
func bestRoleAlertMatch(
	matcher *matching.Matcher, jobs []job.Job, alertKeywords []string, roleName string,
) matching.MatchResult {
	best := matching.MatchResult{Zone: matching.ZoneRed, Reason: "no role alert match"}
	hasResult := false
	for _, record := range jobs {
		result := matcher.EvaluateRoleAlert(record, alertKeywords, roleName)
		if result.Zone == matching.ZoneGreen {
			return result
		}
		if !hasResult || zoneRank(result.Zone) > zoneRank(best.Zone) {
			best = result
			hasResult = true
		}
	}
	return best
}

// maxLogSnippetRunes is a second truncation layer for snippets written to
// logs, in case MatchResult ever carries a longer snippet than the matcher
// budget.
const maxLogSnippetRunes = 160

// formatMatchFields renders the match observability fields appended to
// delivery log lines.
func formatMatchFields(match matching.MatchResult) string {
	if !match.Matched {
		return ""
	}
	return fmt.Sprintf(
		"match_keyword=%s match_field=%s match_zone=%s match_snippet=%s",
		repr(match.Keyword), match.Field, match.Zone,
		repr(truncateLogRunes(match.Snippet, maxLogSnippetRunes)),
	)
}

// formatRoleMatches renders the match of every role in a delivery group so
// role alert sends stay traceable.
func formatRoleMatches(target roleDeliveryGroup) string {
	parts := make([]string, 0, len(target.roleIDs))
	for index, roleID := range target.roleIDs {
		var match matching.MatchResult
		if index < len(target.matches) {
			match = target.matches[index]
		}
		details := formatMatchFields(match)
		if details == "" {
			details = "no match recorded"
		}
		parts = append(parts, fmt.Sprintf("role %d: %s", roleID, details))
	}
	return strings.Join(parts, "; ")
}

// deliveryDetails joins match fields and the detected language into the
// observability suffix of a delivery log line.
func deliveryDetails(match matching.MatchResult, languageNote string) string {
	details := formatMatchFields(match)
	if languageNote != "" {
		if details != "" {
			details += " "
		}
		details += "language=" + languageNote
	}
	return details
}

// groupLanguageDetected reports the language that allowed the group to pass
// the language filter. It returns "undetectable" when the filter allowed the
// group because no fragment could be detected.
func groupLanguageDetected(
	matcher *matching.Matcher, jobs []job.Job, languages []string,
) string {
	for _, record := range jobs {
		outcome := matcher.EvaluateLanguage(record, languages)
		if outcome.Matched {
			if outcome.Detected == "" {
				return "undetectable"
			}
			return outcome.Detected
		}
	}
	return ""
}

// truncateLogRunes bounds a value to at most limit runes on rune boundaries.
func truncateLogRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	count := 0
	for index := range value {
		count++
		if count > limit {
			return value[:index]
		}
	}
	return value
}

func joinCounts(counts map[string]int, order []string) string {
	parts := make([]string, 0, len(counts))
	seen := make(map[string]struct{}, len(counts))
	for _, source := range order {
		count, ok := counts[source]
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d", source, count))
		seen[source] = struct{}{}
	}
	remaining := make([]string, 0)
	for source := range counts {
		if _, ok := seen[source]; !ok {
			remaining = append(remaining, source)
		}
	}
	sort.Strings(remaining)
	for _, source := range remaining {
		parts = append(parts, fmt.Sprintf("%s:%d", source, counts[source]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}
