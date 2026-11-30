package store

import (
	"context"
	"sync"
	"testing"
)

func TestReadOnlyLookupsDoNotCreateGuildRows(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	const unknownGuild int64 = 99

	enabled, err := st.IsExperimentalEnabled(ctx, unknownGuild)
	if err != nil {
		t.Fatalf("IsExperimentalEnabled() unexpected error: %v", err)
	}
	if enabled {
		t.Error("IsExperimentalEnabled() = true for an unknown guild")
	}

	languages, err := st.GetGuildLanguages(ctx, unknownGuild)
	if err != nil {
		t.Fatalf("GetGuildLanguages() unexpected error: %v", err)
	}
	if len(languages) != 0 {
		t.Errorf("GetGuildLanguages() = %v, want none", languages)
	}

	for _, table := range []string{"guild_configs", "guild_portals"} {
		var count int
		if err := st.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE guild_id = ?", unknownGuild,
		).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("%s has %d rows for an unknown guild, want 0", table, count)
		}
	}
}

func TestPoolsSeparateReadersAndWriter(t *testing.T) {
	st := newTestStore(t)

	if got := st.db.read.Stats().MaxOpenConnections; got != ReadPoolSize {
		t.Errorf("read pool max connections = %d, want %d", got, ReadPoolSize)
	}
	if got := st.db.write.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("write pool max connections = %d, want 1", got)
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetChannel(ctx, guild, 123); err != nil {
		t.Fatalf("SetChannel() unexpected error: %v", err)
	}

	var workers sync.WaitGroup
	errs := make(chan error, ReadPoolSize+1)
	for range ReadPoolSize {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 20 {
				if _, err := st.GetGuildConfig(ctx, guild); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for index := range 20 {
			if err := st.SetMaxAgeHours(ctx, guild, float64(index%10)); err != nil {
				errs <- err
				return
			}
		}
	}()
	workers.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent access error: %v", err)
	}
}
