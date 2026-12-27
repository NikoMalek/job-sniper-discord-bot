package monitor

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/dedupe"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/eval"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/keywords"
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
	cvKeywordSkips        int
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
		if !anyMatchesKeyword(m.matcher, allowed, config.Keywords) {
			counters.keywordSkips += len(allowed)
			m.log.Info(fmt.Sprintf(
				"Skipping non-matching job group [%s] (%s) for guild %d",
				label, repr(allowed[0].Title), config.GuildID,
			))
			continue
		}

		// Filtro por keywords del CV del usuario (Parte 4): va justo después
		// del filtro del servidor y antes de cualquier paso de IA. Los
		// servidores sin CVs activos no se ven afectados.
		filtered, err := m.filterByUserKeywords(ctx, config.GuildID, allowed)
		if err != nil {
			m.log.Warn(fmt.Sprintf(
				"Guild %d: CV keyword filter unavailable, delivering without it: %v",
				config.GuildID, err,
			))
		} else if len(filtered) < len(allowed) {
			counters.cvKeywordSkips += len(allowed) - len(filtered)
			m.log.Info(fmt.Sprintf(
				"Guild %d: CV keywords kept %d of %d job(s) in group [%s]",
				config.GuildID, len(filtered), len(allowed), label,
			))
			allowed = filtered
			if len(allowed) == 0 {
				continue
			}
		}

		// Evaluación de IA (Parte 5): una oferta compartida entre servidores
		// genera una sola llamada al modelo por lote de hasta 30 CVs. Los
		// errores de evaluación no bloquean la entrega actual.
		if m.evaluator != nil {
			evalOffers := make([]eval.Offer, 0, len(allowed))
			for _, record := range allowed {
				evalOffers = append(evalOffers, eval.Offer{
					ID:          record.ID,
					Portal:      record.Source,
					Title:       record.Title,
					Description: record.Description,
					Company:     record.Company,
					URL:         record.URL,
					GuildIDs:    []int64{config.GuildID},
				})
			}
			if _, err := m.evaluator.EvaluateOffers(ctx, evalOffers); err != nil {
				m.log.Warn(fmt.Sprintf(
					"Guild %d: evaluación de IA falló: %v", config.GuildID, err))
			}
		}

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
					"Sent job group [%s] (%s) at %s to guild %d",
					groupLabel(fresh), repr(fresh[0].Title), repr(fresh[0].Company),
					config.GuildID,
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
			m.log.Info(fmt.Sprintf(
				"Sent role alert for roles %s to guild %d at %s",
				formatRoleIDs(target.roleIDs), config.GuildID, target.channelID,
			))
			if err := m.sleeper.Sleep(ctx, m.sendPause); err != nil {
				return fmt.Errorf("pause after role alert: %w", err)
			}
		}
	}

	m.log.Info(fmt.Sprintf(
		"Guild %d flush finished: portals=%s sent_by_source=%s unique=%d "+
			"sent_messages=%d sent_variants=%d duplicate_groups=%d grouped_jobs=%d "+
			"already_seen=%d language_skips=%d keyword_skips=%d cv_keyword_skips=%d "+
			"blacklist_skips=%d blacklist_keyword_skips=%d blacklist_origin_skips=%d "+
			"send_failures=%d role_alerts_sent=%d role_alerts_failed=%d",
		config.GuildID, joinCounts(scrapedBySource, sourceOrder),
		joinCounts(sentBySource, sentOrder), len(unique),
		counters.sentMessages, counters.sentVariants, counters.duplicateGroups,
		counters.groupedJobs, counters.alreadySeen, counters.languageSkips,
		counters.keywordSkips, counters.cvKeywordSkips, counters.blacklistSkips,
		counters.blacklistKeywordSkips, counters.blacklistOriginSkips,
		counters.sendFailures,
		counters.roleAlertsSent, counters.roleAlertsFailed,
	))
	return nil
}

type roleDelivery struct {
	roleID    int64
	channelID string
}

type roleDeliveryGroup struct {
	channelID string
	roleIDs   []int64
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
			})
			continue
		}
		groups[index].roleIDs = append(groups[index].roleIDs, target.roleID)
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
		if !anyMatchesKeyword(m.matcher, jobs, alert.Keywords) {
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
		targets = append(targets, roleDelivery{roleID: alert.RoleID, channelID: channelID})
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

func anyMatchesKeyword(
	matcher *matching.Matcher, jobs []job.Job, keywords []string,
) bool {
	for _, record := range jobs {
		for _, keyword := range keywords {
			if matcher.MatchesKeyword(record, keyword) {
				return true
			}
		}
	}
	return false
}

// filterByUserKeywords keeps the jobs that match the keywords of at least one
// active CV of the guild (Parte 4). It returns the input unchanged when the
// guild has no active CVs or none of them carries usable keywords, so guilds
// without CVs keep the current behavior. CVs with invalid or empty keywords
// are skipped with a warning.
func (m *Monitor) filterByUserKeywords(
	ctx context.Context, guildID int64, jobs []job.Job,
) ([]job.Job, error) {
	cvs, err := m.store.ListGuildCVs(ctx, guildID, true)
	if err != nil {
		return nil, fmt.Errorf("list guild cvs: %w", err)
	}
	if len(cvs) == 0 {
		return jobs, nil
	}
	compiled := make([]keywords.Keywords, 0, len(cvs))
	for _, entry := range cvs {
		cvKeywords, err := keywords.ParseKeywords(entry.KeywordsJSON)
		if err != nil {
			m.log.Warn(fmt.Sprintf(
				"Skipping CV %s in guild %d with invalid keywords: %v",
				entry.CVID, guildID, err,
			))
			continue
		}
		if len(cvKeywords.KeywordsRol) == 0 && len(cvKeywords.KeywordsSkills) == 0 {
			continue
		}
		compiled = append(compiled, cvKeywords)
	}
	if len(compiled) == 0 {
		return jobs, nil
	}
	matcher := keywords.NewMatcher(compiled)
	filtered := make([]job.Job, 0, len(jobs))
	for _, record := range jobs {
		if matcher.Match(record.Title, record.Description).Pass {
			filtered = append(filtered, record)
		}
	}
	return filtered, nil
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
