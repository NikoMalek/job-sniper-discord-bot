package store

import (
	"context"
	"reflect"
	"testing"
)

func TestRoleAlertsAddListAndDeduplicate(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if err := store.EnsureRoleAlert(ctx, guild, 100); err != nil {
		t.Fatalf("EnsureRoleAlert() unexpected error: %v", err)
	}
	added, err := store.AddRoleAlertKeywords(ctx, guild, 100, []string{"Junior", "jr", "JUNIOR"})
	if err != nil || !reflect.DeepEqual(added, []string{"junior", "jr"}) {
		t.Fatalf("AddRoleAlertKeywords() = %v, %v", added, err)
	}
	added, err = store.AddRoleAlertKeywords(ctx, guild, 100, []string{"JR", "trainee"})
	if err != nil || !reflect.DeepEqual(added, []string{"trainee"}) {
		t.Fatalf("AddRoleAlertKeywords(second call) = %v, %v", added, err)
	}

	alerts, err := store.GetRoleAlerts(ctx, guild)
	if err != nil {
		t.Fatalf("GetRoleAlerts() unexpected error: %v", err)
	}
	want := []RoleAlert{{RoleID: 100, Active: true, Keywords: []string{"junior", "jr", "trainee"}}}
	if !reflect.DeepEqual(alerts, want) {
		t.Fatalf("GetRoleAlerts() = %#v, want %#v", alerts, want)
	}
}

func TestRoleAlertsRemoveKeywordAndReactivate(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if err := store.EnsureRoleAlert(ctx, guild, 100); err != nil {
		t.Fatalf("EnsureRoleAlert() unexpected error: %v", err)
	}
	if _, err := store.AddRoleAlertKeywords(ctx, guild, 100, []string{"junior", "jr"}); err != nil {
		t.Fatalf("AddRoleAlertKeywords() unexpected error: %v", err)
	}
	removed, err := store.RemoveRoleAlertKeywords(ctx, guild, 100, []string{"JR"})
	if err != nil || !reflect.DeepEqual(removed, []string{"jr"}) {
		t.Fatalf("RemoveRoleAlertKeywords() = %v, %v", removed, err)
	}
	if err := store.DeactivateRoleAlert(ctx, guild, 100); err != nil {
		t.Fatalf("DeactivateRoleAlert() unexpected error: %v", err)
	}
	if err := store.EnsureRoleAlert(ctx, guild, 100); err != nil {
		t.Fatalf("EnsureRoleAlert(reactivate) unexpected error: %v", err)
	}
	alerts, err := store.GetRoleAlerts(ctx, guild)
	if err != nil {
		t.Fatalf("GetRoleAlerts() unexpected error: %v", err)
	}
	want := []RoleAlert{{RoleID: 100, Active: true, Keywords: []string{"junior"}}}
	if !reflect.DeepEqual(alerts, want) {
		t.Fatalf("GetRoleAlerts() = %#v, want %#v", alerts, want)
	}
}

func TestRoleAlertsClearDeletesKeywords(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if err := store.EnsureRoleAlert(ctx, guild, 100); err != nil {
		t.Fatalf("EnsureRoleAlert() unexpected error: %v", err)
	}
	if _, err := store.AddRoleAlertKeywords(ctx, guild, 100, []string{"junior"}); err != nil {
		t.Fatalf("AddRoleAlertKeywords() unexpected error: %v", err)
	}
	removed, err := store.RemoveRoleAlert(ctx, guild, 100)
	if err != nil || !removed {
		t.Fatalf("RemoveRoleAlert() = %v, %v, want true, nil", removed, err)
	}
	alerts, err := store.GetRoleAlerts(ctx, guild)
	if err != nil || len(alerts) != 0 {
		t.Fatalf("GetRoleAlerts() = %#v, %v, want empty", alerts, err)
	}
}

func TestRoleAlertChannelDefaultsToNormalChannel(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	channel, err := store.GetRoleAlertChannel(ctx, guild)
	if err != nil || channel != nil {
		t.Fatalf("GetRoleAlertChannel() = %v, %v, want nil, nil", channel, err)
	}
	dedicated := int64(999)
	if err := store.SetRoleAlertChannel(ctx, guild, &dedicated); err != nil {
		t.Fatalf("SetRoleAlertChannel() unexpected error: %v", err)
	}
	channel, err = store.GetRoleAlertChannel(ctx, guild)
	if err != nil || channel == nil || *channel != dedicated {
		t.Fatalf("GetRoleAlertChannel() = %v, %v, want %d", channel, err, dedicated)
	}
	if err := store.SetRoleAlertChannel(ctx, guild, nil); err != nil {
		t.Fatalf("SetRoleAlertChannel(nil) unexpected error: %v", err)
	}
	channel, err = store.GetRoleAlertChannel(ctx, guild)
	if err != nil || channel != nil {
		t.Fatalf("GetRoleAlertChannel() after reset = %v, %v, want nil", channel, err)
	}
}

func TestRoleAlertKeywordsAreIsolatedPerGuildAndRole(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	for _, roleID := range []int64{100, 200} {
		if err := store.EnsureRoleAlert(ctx, guild, roleID); err != nil {
			t.Fatalf("EnsureRoleAlert(%d) unexpected error: %v", roleID, err)
		}
	}
	if _, err := store.AddRoleAlertKeywords(ctx, guild, 100, []string{"junior"}); err != nil {
		t.Fatalf("AddRoleAlertKeywords() unexpected error: %v", err)
	}
	if _, err := store.AddRoleAlertKeywords(ctx, guild, 200, []string{"golang"}); err != nil {
		t.Fatalf("AddRoleAlertKeywords(other role) unexpected error: %v", err)
	}
	if err := store.EnsureRoleAlert(ctx, otherGuild, 100); err != nil {
		t.Fatalf("EnsureRoleAlert(other guild) unexpected error: %v", err)
	}
	if _, err := store.AddRoleAlertKeywords(ctx, otherGuild, 100, []string{"senior"}); err != nil {
		t.Fatalf("AddRoleAlertKeywords(other guild) unexpected error: %v", err)
	}

	alerts, err := store.GetRoleAlerts(ctx, guild)
	if err != nil {
		t.Fatalf("GetRoleAlerts() unexpected error: %v", err)
	}
	want := []RoleAlert{
		{RoleID: 100, Active: true, Keywords: []string{"junior"}},
		{RoleID: 200, Active: true, Keywords: []string{"golang"}},
	}
	if !reflect.DeepEqual(alerts, want) {
		t.Fatalf("GetRoleAlerts() = %#v, want %#v", alerts, want)
	}
}
