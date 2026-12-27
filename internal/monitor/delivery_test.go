package monitor

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
	"github.com/pemistahl/lingua-go"
)

func TestDeliverMarksBeforeSendAndPauses(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Coalesce = 2 * time.Millisecond
		options.SendPause = time.Millisecond
	})
	config := channelConfig(1, 10)
	monitor.enqueueResults(config, []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "delivery and flush log", func() bool {
		_, groups := deps.sender.snapshot()
		return len(groups) == 1 && strings.Contains(deps.logs.String(), "flush finished")
	})
	channels, groups := deps.sender.snapshot()
	if channels[0] != "10" || len(groups[0]) != 1 {
		t.Fatalf("delivery = %q, %#v", channels, groups)
	}
	marks, removals := deps.store.snapshot()
	if want := []store.NotifiedKey{{Source: "LinkedIn", JobID: "job-1"}}; !reflect.DeepEqual(marks, want) {
		t.Fatalf("marks = %#v, want %#v", marks, want)
	}
	if len(removals) != 0 {
		t.Fatalf("removals = %#v, want none", removals)
	}
	sleeps := deps.sleeper.sleeps()
	if len(sleeps) < 2 || sleeps[0] != 2*time.Millisecond || sleeps[1] != time.Millisecond {
		t.Fatalf("sleeps = %v, want coalescing delay then send pause", sleeps)
	}
}

func TestDeliverAppliesSkipReasonsInOrder(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	config := channelConfig(1, 10)
	config.BlacklistedCompanies = []string{"badcorp"}
	config.BlacklistedKeywords = []string{"intern"}
	config.Keywords = []string{"python"}
	monitor.enqueueResults(config, []job.Job{
		jobRecord("company", "LinkedIn", "Python engineer", "BadCorp Inc"),
		jobRecord("keyword", "LinkedIn", "Senior intern", "Good Corp"),
		jobRecord("keyword-miss", "LinkedIn", "Data analyst", "Good Corp"),
		jobRecord("fresh", "LinkedIn", "Python developer", "Good Corp"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 1 || groups[0][0].ID != "fresh" {
		t.Fatalf("delivered groups = %#v, want only fresh job", groups)
	}
	marks, _ := deps.store.snapshot()
	if len(marks) != 1 || marks[0].JobID != "fresh" {
		t.Fatalf("marks = %#v, want only fresh job", marks)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Skipping blacklisted company BadCorp Inc",
		"Skipping blacklisted keyword 'intern' in title 'Senior intern'",
		"Skipping non-matching job group",
		"blacklist_skips=1 blacklist_keyword_skips=1",
		"keyword_skips=1",
		"sent_messages=1 sent_variants=1",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverCountsLanguageSkips(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Matcher = matchingWithDetector(lingua.Spanish)
	})
	config := channelConfig(1, 10)
	config.Languages = []string{"english"}
	monitor.enqueueResults(config, []job.Job{
		jobRecord("lang", "LinkedIn", "Python engineer position", "Good Corp"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none", groups)
	}
	if !strings.Contains(deps.logs.String(), "language_skips=1") {
		t.Fatalf("logs do not contain language skip:\n%s", deps.logs.String())
	}
}

func TestDeliverSkipsBlacklistedOriginsWithoutDroppingOtherPortals(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	config := channelConfig(1, 10)
	config.BlacklistedOrigins = []string{"whatjobs"}

	blockedSolo := jobRecord("fh-1", "Freehire", "Python developer", "SomeCorp")
	blockedSolo.Origin = "🌐 WhatJobs"

	allowedATS := jobRecord("fh-2", "Freehire", "Python backend", "GoodCorp")
	allowedATS.Origin = "🏢 Greenhouse (ATS)"

	linkedInCopy := jobRecord("li-1", "LinkedIn", "Python engineer", "SharedCorp")
	freehireBlockedCopy := jobRecord("fh-3", "Freehire", "Python engineer", "SharedCorp")
	freehireBlockedCopy.Origin = "🌐 WhatJobs"
	freehireBlockedCopy.URL = linkedInCopy.URL

	monitor.enqueueResults(config, []job.Job{
		blockedSolo,
		allowedATS,
		linkedInCopy,
		freehireBlockedCopy,
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 2 {
		t.Fatalf("delivered groups = %#v, want 2 groups (allowedATS and linkedInCopy)", groups)
	}
	if len(groups[0]) != 1 || groups[0][0].ID != "fh-2" {
		t.Fatalf("group[0] = %#v, want fh-2", groups[0])
	}
	if len(groups[1]) != 1 || groups[1][0].ID != "li-1" {
		t.Fatalf("group[1] = %#v, want li-1 without blocked Freehire variant", groups[1])
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Skipping blacklisted origin '🌐 WhatJobs' for job Freehire:fh-1",
		"Skipping blacklisted origin '🌐 WhatJobs' for job Freehire:fh-3",
		"blacklist_origin_skips=2",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverEvaluatesCompanyAndKeywordBlacklistsBeforeOriginFilter(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	config := channelConfig(1, 10)
	config.BlacklistedCompanies = []string{"badcorp"}
	config.BlacklistedKeywords = []string{"intern"}
	config.BlacklistedOrigins = []string{"whatjobs"}

	// Group 1: shared specific URL where only the WhatJobs variant carries the
	// blacklisted company name. Company veto must still drop the whole group.
	directCompanyAlias := jobRecord("li-comp", "LinkedIn", "Python engineer", "Confidential")
	directCompanyAlias.URL = "https://careers.example.com/jobs/12345"
	blockedOriginBadCompany := jobRecord("fh-comp", "Freehire", "Python engineer", "BadCorp S.A.")
	blockedOriginBadCompany.Origin = "🌐 WhatJobs"
	blockedOriginBadCompany.URL = directCompanyAlias.URL

	// Group 2: shared specific URL where only the WhatJobs variant carries the
	// blacklisted title keyword. Keyword veto must still drop the whole group.
	directCleanTitle := jobRecord("li-kw", "LinkedIn", "Python engineer", "GoodCorp")
	directCleanTitle.URL = "https://careers.example.com/jobs/67890"
	blockedOriginBadKeyword := jobRecord("fh-kw", "Freehire", "Python intern", "GoodCorp")
	blockedOriginBadKeyword.Origin = "🌐 WhatJobs"
	blockedOriginBadKeyword.URL = directCleanTitle.URL

	monitor.enqueueResults(config, []job.Job{
		directCompanyAlias,
		blockedOriginBadCompany,
		directCleanTitle,
		blockedOriginBadKeyword,
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none when group violates company/keyword blacklist", groups)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"blacklist_skips=2",
		"blacklist_keyword_skips=2",
		"blacklist_origin_skips=0",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverGroupsDuplicateVariants(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	first := jobRecord("one", "LinkedIn", "Python engineer", "Acme")
	second := jobRecord("two", "Get on Board", "Python engineer", "Acme")
	second.URL = first.URL
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{first, second})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 2 {
		t.Fatalf("delivered groups = %#v, want one group with two variants", groups)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Duplicate group detected for guild 1",
		"duplicate_groups=1 grouped_jobs=2",
		"sent_variants=2",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverSkipsAlreadyNotifiedVariants(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.notified[store.NotifiedKey{Source: "LinkedIn", JobID: "seen"}] = struct{}{}
	})
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{
		jobRecord("seen", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none", groups)
	}
	if !strings.Contains(deps.logs.String(), "already_seen=1") {
		t.Fatalf("logs do not contain already_seen:\n%s", deps.logs.String())
	}
}

func TestDeliverRollsBackFailedSend(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.sender.success = false
	})
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	_, removals := deps.store.snapshot()
	want := []store.NotifiedKey{{Source: "LinkedIn", JobID: "job-1"}}
	if !reflect.DeepEqual(removals, want) {
		t.Fatalf("removals = %#v, want %#v", removals, want)
	}
	if !strings.Contains(deps.logs.String(), "send_failures=1") {
		t.Fatalf("logs do not contain send failure:\n%s", deps.logs.String())
	}
	if sleeps := deps.sleeper.sleeps(); len(sleeps) < 2 {
		t.Fatalf("sleeps = %v, want coalescing and next-loop sleeps", sleeps)
	}
}

func TestDeliverSkipsWhenChannelIsUnavailable(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.channels.available = false
	})
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "flush task cleanup", func() bool {
		monitor.mu.Lock()
		defer monitor.mu.Unlock()
		return len(monitor.flushTasks) == 0
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none", groups)
	}
	marks, _ := deps.store.snapshot()
	if len(marks) != 0 {
		t.Fatalf("marks = %#v, want none", marks)
	}
}

func TestDeliverReturnsMarkAndSendErrors(t *testing.T) {
	ctx := context.Background()
	monitor, _ := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.markErr = map[store.NotifiedKey]error{
			{Source: "LinkedIn", JobID: "job-1"}: errors.New("write failed"),
		}
	})
	config := channelConfig(1, 10)
	err := monitor.deliver(ctx, config, []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("deliver() error = %v, want wrapped write failure", err)
	}

	monitor, _ = setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.sender.err = errors.New("discord failed")
	})
	err = monitor.deliver(ctx, config, []job.Job{
		jobRecord("job-2", "LinkedIn", "Python engineer", "Acme"),
	})
	if err == nil || !strings.Contains(err.Error(), "discord failed") {
		t.Fatalf("deliver() error = %v, want wrapped send failure", err)
	}
}

func TestDeliverSendsRoleAlertsInAdditionToNormal(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {
				{RoleID: 100, Active: true, Keywords: []string{"junior", "jr", "trainee"}},
				{RoleID: 200, Active: true, Keywords: []string{"golang", "backend go"}},
				{RoleID: 300, Active: true, Keywords: []string{"ruby"}},
			},
		}
	})
	config := channelConfig(1, 10)
	err := monitor.deliver(context.Background(), config, []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior golang", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}

	wantRoles := []int64{100, 200}
	if roles := deps.sender.roleSnapshot(); !reflect.DeepEqual(roles, wantRoles) {
		t.Fatalf("sender roles = %v, want %v", roles, wantRoles)
	}
	channels, groups := deps.sender.snapshot()
	wantChannels := []string{"10", "10"}
	if !reflect.DeepEqual(channels, wantChannels) {
		t.Fatalf("sender channels = %v, want %v", channels, wantChannels)
	}
	if len(groups) != 2 {
		t.Fatalf("sender groups = %d, want 2", len(groups))
	}
	wantRoleGroups := [][]int64{nil, {100, 200}}
	if got := deps.sender.roleGroups(); !reflect.DeepEqual(got, wantRoleGroups) {
		t.Fatalf("sender role groups = %#v, want %#v", got, wantRoleGroups)
	}
	if !strings.Contains(deps.logs.String(), "role_alerts_sent=2") {
		t.Fatalf("logs do not contain role alert count:\n%s", deps.logs.String())
	}
}

func TestDeliverRoleAlertsUseDedicatedChannel(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {{RoleID: 100, Active: true, Keywords: []string{"junior"}}},
		}
		deps.store.roleChannels = map[int64]*int64{1: int64Pointer(20)}
	})
	err := monitor.deliver(context.Background(), channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	channels, _ := deps.sender.snapshot()
	want := []string{"10", "20"}
	if !reflect.DeepEqual(channels, want) {
		t.Fatalf("sender channels = %v, want %v", channels, want)
	}
}

func TestDeliverSkipsRoleAlertsWhenExperimentalIsDisabled(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.experimentalEnabled = false
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {{RoleID: 100, Active: true, Keywords: []string{"junior"}}},
		}
	})
	err := monitor.deliver(context.Background(), channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	if roles := deps.sender.roleSnapshot(); len(roles) != 0 {
		t.Fatalf("sender roles = %v, want no role alert", roles)
	}
}

func TestDeliverDeactivatesMissingRole(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.Roles = &fakeRoleResolver{roles: map[int64]bool{100: true, 200: false}}
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {
				{RoleID: 100, Active: true, Keywords: []string{"junior"}},
				{RoleID: 200, Active: true, Keywords: []string{"golang"}},
			},
		}
	})
	err := monitor.deliver(context.Background(), channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior golang", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	wantRoles := []int64{100}
	if roles := deps.sender.roleSnapshot(); !reflect.DeepEqual(roles, wantRoles) {
		t.Fatalf("sender roles = %v, want %v", roles, wantRoles)
	}
	wantDeactivated := []roleKey{{guildID: 1, roleID: 200}}
	if !reflect.DeepEqual(deps.store.deactivatedRoles, wantDeactivated) {
		t.Fatalf("deactivated roles = %#v, want %#v", deps.store.deactivatedRoles, wantDeactivated)
	}
	if !strings.Contains(deps.logs.String(), "Deactivated missing role 200") {
		t.Fatalf("logs do not mention deactivation:\n%s", deps.logs.String())
	}
}

func TestFlushLoopBoundsGuildConcurrency(t *testing.T) {
	release := make(chan struct{})
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.MaxFlushes = 1
		deps.sender.block = release
	})
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{
		jobRecord("guild-1", "LinkedIn", "Python engineer", "Acme"),
	})
	monitor.enqueueResults(channelConfig(2, 20), []job.Job{
		jobRecord("guild-2", "LinkedIn", "Python developer", "Acme"),
	})
	waitFor(t, "first delivery", func() bool {
		channels, _ := deps.sender.snapshot()
		return len(channels) == 1
	})
	if got := deps.sender.maxConcurrent(); got != 1 {
		t.Fatalf("max concurrent deliveries = %d, want 1", got)
	}
	if channels, _ := deps.sender.snapshot(); len(channels) != 1 {
		t.Fatalf("deliveries while blocked = %q, want one", channels)
	}
	close(release)
	waitFor(t, "second delivery", func() bool {
		channels, _ := deps.sender.snapshot()
		return len(channels) == 2
	})
	if got := deps.sender.maxConcurrent(); got != 1 {
		t.Fatalf("max concurrent deliveries = %d, want 1", got)
	}
}

func TestFlushLoopCancelsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := newGateSleeper()
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Sleeper = gate
	})
	monitor.setRoot(ctx)
	monitor.enqueueResults(channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	<-gate.entered
	cancel()
	waitFor(t, "flush task cleanup", func() bool {
		monitor.mu.Lock()
		defer monitor.mu.Unlock()
		return len(monitor.flushTasks) == 0
	})
	_, groups := deps.sender.snapshot()
	if len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none", groups)
	}
}

func TestFlushLoopCoalescesResults(t *testing.T) {
	gate := newGateSleeper()
	coalesceDelay := 7 * time.Millisecond
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Sleeper = gate
		options.Coalesce = coalesceDelay
	})
	config := channelConfig(1, 10)
	monitor.enqueueResults(config, []job.Job{
		jobRecord("first", "LinkedIn", "Python engineer", "Acme"),
	})
	<-gate.entered
	monitor.enqueueResults(config, []job.Job{
		jobRecord("second", "LinkedIn", "Python developer", "Acme"),
	})
	gate.release <- struct{}{}
	for i := 0; i < 10; i++ {
		monitor.mu.Lock()
		pendingTasks := len(monitor.flushTasks)
		monitor.mu.Unlock()
		if pendingTasks == 0 {
			break
		}
		select {
		case <-gate.entered:
			gate.release <- struct{}{}
		default:
			time.Sleep(time.Millisecond)
		}
	}
	monitor.mu.Lock()
	pendingTasks := len(monitor.flushTasks)
	monitor.mu.Unlock()
	if pendingTasks != 0 {
		_, debugGroups := deps.sender.snapshot()
		t.Fatalf("flush tasks = %d, sleeps = %v, groups = %#v", pendingTasks, gate.durations, debugGroups)
	}
	_, groups := deps.sender.snapshot()
	if len(groups) != 2 {
		t.Fatalf("delivered groups = %#v, want two groups from one flush", groups)
	}
	ids := make([]string, 0, len(groups))
	for _, group := range groups {
		if len(group) != 1 {
			t.Fatalf("group = %#v, want one job", group)
		}
		ids = append(ids, group[0].ID)
	}
	if want := []string{"first", "second"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("delivered jobs = %v, want %v", ids, want)
	}
	durations := gate.durations
	if len(durations) == 0 || durations[0] != coalesceDelay {
		t.Fatalf("first sleep = %v, want coalescing delay", durations)
	}
	pauses := 0
	for _, duration := range durations {
		if duration == time.Millisecond {
			pauses++
		}
	}
	if pauses != 2 {
		t.Fatalf("send pauses = %d, want 2; durations = %v", pauses, durations)
	}
}

func TestGroupRoleTargetsByChannel(t *testing.T) {
	targets := []roleDelivery{
		{roleID: 100, channelID: "10"},
		{roleID: 200, channelID: "20"},
		{roleID: 300, channelID: "10"},
	}
	want := []roleDeliveryGroup{
		{channelID: "10", roleIDs: []int64{100, 300}, matches: []matching.MatchResult{{}, {}}},
		{channelID: "20", roleIDs: []int64{200}, matches: []matching.MatchResult{{}}},
	}
	if got := groupRoleTargets(targets); !reflect.DeepEqual(got, want) {
		t.Fatalf("groupRoleTargets() = %#v, want %#v", got, want)
	}
}

func TestDeliverLogsMatchDetailsForNormalSend(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	config := channelConfig(1, 10)
	config.Keywords = []string{"python"}
	monitor.enqueueResults(config, []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	logs := deps.logs.String()
	for _, want := range []string{
		"Sent job group",
		"match_keyword='python'",
		"match_field=title",
		"match_zone=green",
		"match_snippet='python engineer'",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverLogsMatchDetailsForRoleAlert(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {{RoleID: 100, Active: true, Keywords: []string{"junior"}}},
		}
	})
	err := monitor.deliver(context.Background(), channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Sent role alert for roles 100",
		"role 100: match_keyword='junior'",
		"match_field=title",
		"match_zone=green",
		"match_snippet='python engineer junior'",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverRoleAlertLogIncludesPerRoleMatches(t *testing.T) {
	monitor, deps := setupMonitor(t, func(_ *Options, deps *testDeps) {
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {
				{RoleID: 100, Active: true, Keywords: []string{"junior"}},
				{RoleID: 200, Active: true, Keywords: []string{"golang"}},
			},
		}
	})
	err := monitor.deliver(context.Background(), channelConfig(1, 10), []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer junior golang", "Acme"),
	})
	if err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Sent role alert for roles 100,200",
		"role 100: match_keyword='junior'",
		"role 200: match_keyword='golang'",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverLogsLanguageFilterPass(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.Logger = slog.New(slog.NewTextHandler(deps.logs, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}))
	})
	config := channelConfig(1, 10)
	config.Languages = []string{"english"}
	monitor.enqueueResults(config, []job.Job{
		jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	logs := deps.logs.String()
	for _, want := range []string{
		"passed language filter",
		"detected=english",
		"language=english",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverLogsUndetectableLanguagePass(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.Logger = slog.New(slog.NewTextHandler(deps.logs, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}))
	})
	config := channelConfig(1, 10)
	config.Languages = []string{"spanish"}
	short := jobRecord("job-1", "LinkedIn", "Py dev", "Acme")
	short.Description = "breve"
	monitor.enqueueResults(config, []job.Job{short})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})
	if !strings.Contains(deps.logs.String(), "detected=undetectable") {
		t.Fatalf("logs do not contain undetectable language pass:\n%s", deps.logs.String())
	}
}

type fakeNamedRoleResolver struct {
	fakeRoleResolver
	names map[int64]string
}

func (r *fakeNamedRoleResolver) RoleName(_ context.Context, _, roleID int64) (string, error) {
	return r.names[roleID], nil
}

func fullTestMatcher(t *testing.T, language lingua.Language) *matching.Matcher {
	t.Helper()
	catalog, err := data.Load(context.Background())
	if err != nil {
		t.Fatalf("data.Load() error = %v", err)
	}
	return matching.NewWithCatalog(catalog, fakeDetector{language: language})
}

func TestDeliverRejectsInvalidGrayZoneAction(t *testing.T) {
	depsStore := newFakeStore()
	_, err := New(context.Background(), Options{
		Store:          depsStore,
		Portals:        &fakePortalLookup{},
		Channels:       &fakeChannelResolver{available: true},
		Sender:         &fakeJobSender{success: true},
		GrayZoneAction: GrayZoneAction("unknown"),
	})
	if err == nil || !strings.Contains(err.Error(), "invalid gray zone action") {
		t.Fatalf("New() error = %v, want invalid gray zone action", err)
	}
}

func TestDeliverGrayZonePolicyAllowAndSkip(t *testing.T) {
	grayJob := jobRecord("gray-1", "LinkedIn", "Analista de Operaciones", "Acme")
	grayJob.Description = "Oportunidad de desarrollo profesional en el área."
	greenJob := jobRecord("green-1", "LinkedIn", "Desarrollador Backend", "Acme")

	t.Run("default allow delivers gray zone and logs it", func(t *testing.T) {
		monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
			options.Matcher = fullTestMatcher(t, lingua.Spanish)
		})
		config := channelConfig(1, 10)
		config.Keywords = []string{"desarrollo", "backend"}
		if err := monitor.deliver(context.Background(), config, []job.Job{grayJob, greenJob}); err != nil {
			t.Fatalf("deliver() error = %v", err)
		}
		_, groups := deps.sender.snapshot()
		if len(groups) != 2 {
			t.Fatalf("delivered groups = %#v, want 2 (gray and green)", groups)
		}
		logs := deps.logs.String()
		for _, want := range []string{
			"Allowing gray-zone job group",
			"match_zone=gray",
			"gray_zone_allowed=1",
			"gray_zone_skips=0",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs do not contain %q:\n%s", want, logs)
			}
		}
	})

	t.Run("skip suppresses gray zone while delivering green", func(t *testing.T) {
		monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
			options.Matcher = fullTestMatcher(t, lingua.Spanish)
			options.GrayZoneAction = GrayZoneSkip
		})
		config := channelConfig(1, 10)
		config.Keywords = []string{"desarrollo", "backend"}
		if err := monitor.deliver(context.Background(), config, []job.Job{grayJob, greenJob}); err != nil {
			t.Fatalf("deliver() error = %v", err)
		}
		_, groups := deps.sender.snapshot()
		if len(groups) != 1 || groups[0][0].ID != "green-1" {
			t.Fatalf("delivered groups = %#v, want only green-1", groups)
		}
		logs := deps.logs.String()
		for _, want := range []string{
			"Skipping gray-zone job group",
			"gray_zone_allowed=0",
			"gray_zone_skips=1",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs do not contain %q:\n%s", want, logs)
			}
		}
	})
}

func TestDeliverThreeZoneAndRoleAlertRegressions(t *testing.T) {
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.Matcher = fullTestMatcher(t, lingua.Spanish)
		options.Roles = &fakeNamedRoleResolver{
			fakeRoleResolver: fakeRoleResolver{roles: map[int64]bool{100: true}},
			names:            map[int64]string{100: "Alerta Junior"},
		}
		deps.store.experimentalEnabled = true
		deps.store.roleAlerts = map[int64][]store.RoleAlert{
			1: {{
				RoleID:   100,
				Active:   true,
				Keywords: []string{"junior", "jr", "trainee", "entry level", "sin experiencia", "primer empleo", "titulado"},
			}},
		}
	})

	config := channelConfig(1, 10)
	config.Keywords = []string{"ingeniero de software", "desarrollo", "ti", "it", "backend", "web"}

	copec := jobRecord("copec", "BNE", "Operador/a de Planta - Planta Puerto Chacabuco", "Copec S.A.")
	copec.Description = "Operación de planta industrial.\n\n" +
		"Diversidad e Inclusión\nEn Copec S.A. valoramos la diversidad como un pilar fundamental " +
		"para el desarrollo de una propuesta de valor sostenible."

	canonical := jobRecord("canonical", "LinkedIn", "Senior Security Operations Engineer", "Canonical")
	canonical.Description = "Protect our infrastructure and make sure it stays resilient. Mentorship to junior engineers."

	afc := jobRecord("afc", "Trabajando.com", "Jefe de Proyectos de Desarrollo TI", "AFC Chile")
	afc.Description = "Requisitos: Titulado en Ingeniería Civil Informática."

	semiSenior := jobRecord("semi-sr", "LinkedIn", "Desarrollador Backend Semi Senior", "TechCo")
	semiSenior.Description = "Perfil junior o semi senior con experiencia en backend y cloud."

	juniorWeb := jobRecord("jr-web", "FirstJob", "Desarrollador Web", "StartupCL")
	juniorWeb.Description = "Buscamos personas sin experiencia previa, primer empleo en desarrollo web."

	if err := monitor.deliver(context.Background(), config, []job.Job{
		copec, canonical, afc, semiSenior, juniorWeb,
	}); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}

	_, groups := deps.sender.snapshot()
	roleGroups := deps.sender.roleGroups()
	normalSent := make([]string, 0)
	roleSent := make([]string, 0)
	for i, group := range groups {
		if len(roleGroups[i]) == 0 {
			normalSent = append(normalSent, group[0].ID)
		} else {
			roleSent = append(roleSent, group[0].ID)
		}
	}
	wantNormal := []string{"afc", "semi-sr", "jr-web"}
	if !reflect.DeepEqual(normalSent, wantNormal) {
		t.Fatalf("normal deliveries = %v, want %v", normalSent, wantNormal)
	}
	wantRoles := []string{"semi-sr", "jr-web"}
	if !reflect.DeepEqual(roleSent, wantRoles) {
		t.Fatalf("role alert deliveries = %v, want %v", roleSent, wantRoles)
	}
}

func TestBestKeywordMatchPrefersStrongerZoneAcrossVariants(t *testing.T) {
	matcher := fullTestMatcher(t, lingua.Spanish)
	gray := jobRecord("1", "LinkedIn", "Analista", "Acme")
	gray.Description = "Oportunidad de desarrollo profesional."
	green := jobRecord("2", "Get on Board", "Desarrollador Backend", "Acme")
	green.Description = "API en Go."

	res := bestKeywordMatch(matcher, []job.Job{gray, green}, []string{"desarrollo", "backend"}, nil)
	if res.Zone != matching.ZoneGreen || res.Keyword != "backend" {
		t.Fatalf("bestKeywordMatch() = %#v, want ZoneGreen backend", res)
	}
}
