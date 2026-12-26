package monitor

import (
	"errors"
	"strings"
	"testing"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

// TestDeliverFiltersByUserCVKeywords cubre el criterio de aceptación de la
// Parte 4: un CV de QA no recibe ofertas de "Desarrollador" aunque el filtro
// del servidor las deje pasar.
func TestDeliverFiltersByUserCVKeywords(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	deps.store.guildCVs = map[int64][]store.GuildCV{
		1: {{
			GuildID:       1,
			CVID:          "cv-qa",
			DiscordUserID: 42,
			MinMatch:      4,
			Active:        true,
			KeywordsJSON:  `{"keywords_rol":["qa","quality assurance"],"keywords_skills":["testing","selenium"]}`,
		}},
	}
	config := channelConfig(1, 10)
	config.Keywords = []string{"desarrollador", "qa"}

	monitor.enqueueResults(config, []job.Job{
		jobRecord("dev", "LinkedIn", "Desarrollador Full Stack", "Acme"),
		jobRecord("qa", "LinkedIn", "QA Analyst", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 1 || groups[0][0].ID != "qa" {
		t.Fatalf("delivered groups = %#v, want only the QA job", groups)
	}
	marks, _ := deps.store.snapshot()
	if len(marks) != 1 || marks[0].JobID != "qa" {
		t.Fatalf("marks = %#v, want only the QA job", marks)
	}
	logs := deps.logs.String()
	if !strings.Contains(logs, "cv_keyword_skips=1") {
		t.Fatalf("logs do not contain cv_keyword_skips=1:\n%s", logs)
	}
	if !strings.Contains(logs, "CV keywords kept 0 of 1 job(s)") {
		t.Fatalf("logs do not contain the CV skip detail:\n%s", logs)
	}
}

func TestDeliverIgnoresInactiveCVs(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	deps.store.guildCVs = map[int64][]store.GuildCV{
		1: {{
			GuildID:      1,
			CVID:         "cv-qa",
			Active:       false,
			KeywordsJSON: `{"keywords_rol":["qa"]}`,
		}},
	}
	config := channelConfig(1, 10)
	config.Keywords = []string{"desarrollador", "qa"}

	monitor.enqueueResults(config, []job.Job{
		jobRecord("dev", "LinkedIn", "Desarrollador Full Stack", "Acme"),
		jobRecord("qa", "LinkedIn", "QA Analyst", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 2 {
		t.Fatalf("delivered groups = %#v, want both jobs (CV is inactive)", groups)
	}
	if !strings.Contains(deps.logs.String(), "cv_keyword_skips=0") {
		t.Fatalf("logs do not contain cv_keyword_skips=0:\n%s", deps.logs.String())
	}
}

func TestDeliverCVFilterFailsOpenOnStoreError(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	deps.store.guildCVsErr = errors.New("db unavailable")
	config := channelConfig(1, 10)
	config.Keywords = []string{"desarrollador"}

	monitor.enqueueResults(config, []job.Job{
		jobRecord("dev", "LinkedIn", "Desarrollador Full Stack", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 1 || groups[0][0].ID != "dev" {
		t.Fatalf("delivered groups = %#v, want the job delivered without the filter", groups)
	}
	if !strings.Contains(deps.logs.String(), "CV keyword filter unavailable") {
		t.Fatalf("logs do not contain the fail-open warning:\n%s", deps.logs.String())
	}
}

func TestDeliverCVKeywordsMatchSkillsInDescription(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	deps.store.guildCVs = map[int64][]store.GuildCV{
		1: {{
			GuildID:      1,
			CVID:         "cv-dev",
			Active:       true,
			KeywordsJSON: `{"keywords_rol":[],"keywords_skills":["go","docker"]}`,
		}},
	}
	config := channelConfig(1, 10)
	config.Keywords = []string{"backend"}

	backend := jobRecord("be", "LinkedIn", "Backend Engineer", "Acme")
	backend.Description = "Buscamos experiencia en Go y Docker."
	other := jobRecord("fe", "LinkedIn", "Backend Engineer", "Other")
	other.Description = "Trabajamos con PHP y MySQL."

	monitor.enqueueResults(config, []job.Job{backend, other})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 1 || groups[0][0].ID != "be" {
		t.Fatalf("delivered groups = %#v, want only the job with 2 matching skills", groups)
	}
}

func TestDeliverSkipsCVsWithoutUsableKeywords(t *testing.T) {
	monitor, deps := setupMonitor(t, nil)
	deps.store.guildCVs = map[int64][]store.GuildCV{
		1: {
			{GuildID: 1, CVID: "cv-empty", Active: true, KeywordsJSON: ""},
			{GuildID: 1, CVID: "cv-bad", Active: true, KeywordsJSON: `{invalid`},
		},
	}
	config := channelConfig(1, 10)
	config.Keywords = []string{"desarrollador"}

	monitor.enqueueResults(config, []job.Job{
		jobRecord("dev", "LinkedIn", "Desarrollador Full Stack", "Acme"),
	})
	waitFor(t, "flush log", func() bool {
		return strings.Contains(deps.logs.String(), "flush finished")
	})

	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || len(groups[0]) != 1 || groups[0][0].ID != "dev" {
		t.Fatalf("delivered groups = %#v, want the job delivered (no usable CV keywords)", groups)
	}
	logs := deps.logs.String()
	if !strings.Contains(logs, "with invalid keywords") {
		t.Fatalf("logs do not contain the invalid keywords warning:\n%s", logs)
	}
	if !strings.Contains(logs, "cv_keyword_skips=0") {
		t.Fatalf("logs do not contain cv_keyword_skips=0:\n%s", logs)
	}
}
