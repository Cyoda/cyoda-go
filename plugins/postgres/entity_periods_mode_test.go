package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// The installation mode: the variable that chooses it, the check that it still
// matches the database, and the factory's own reading of it.

func TestEnvEntityPeriods(t *testing.T) {
	const key = "CYODA_POSTGRES_ENTITY_PERIODS"
	env := func(v string) func(string) string {
		return func(k string) string {
			switch k {
			case key:
				return v
			case "CYODA_POSTGRES_URL":
				return "postgres://u:p@localhost:5432/db"
			}
			return ""
		}
	}
	for v, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false} {
		if got, err := envEntityPeriods(env(v)); err != nil || got != want {
			t.Errorf("envEntityPeriods(%q) = %v, %v, want %v", v, got, err, want)
		}
		if cfg, err := parseConfig(env(v)); err != nil || cfg.EntityPeriods != want {
			t.Errorf("parseConfig with %q: EntityPeriods = %v, %v, want %v", v, cfg.EntityPeriods, err, want)
		}
	}
	for v, want := range map[string]string{
		"maybe": key + `="maybe" is not a boolean`,
		"on":    key + `="on" is not a boolean`,
		" ":     key + `=" " is not a boolean`,
	} {
		if _, err := envEntityPeriods(env(v)); err == nil || err.Error() != want {
			t.Errorf("envEntityPeriods(%q) error = %v, want %s", v, err, want)
		}
		if _, err := parseConfig(env(v)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parseConfig with %q: error = %v, want %s", v, err, want)
		}
		t.Setenv(key, v)
		if err := RunMigrateWithDSN(context.Background(), "postgres://unused"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("RunMigrateWithDSN with %q: error = %v, want %s", v, err, want)
		}
	}
}

func TestEnsureSchema_ModeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		mismatch  string
	}{
		{"with", true, "CYODA_POSTGRES_ENTITY_PERIODS=false, but this database was installed with the period table. " +
			"The mode is fixed at installation: set CYODA_POSTGRES_ENTITY_PERIODS=true on every node."},
		{"without", false, "CYODA_POSTGRES_ENTITY_PERIODS=true, but this database was installed without the period table. " +
			"The mode is fixed at installation: set CYODA_POSTGRES_ENTITY_PERIODS=false on every node."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dsn := freshDatabase(t)
			pool := openPool(t, dsn)
			if err := ensureSchema(ctx, pool, true, 5*time.Minute, tc.installed); err != nil {
				t.Fatalf("install: %v", err)
			}
			starts := map[string]func(periods bool) error{
				"auto-migrate":    func(p bool) error { return ensureSchema(ctx, pool, true, 5*time.Minute, p) },
				"no auto-migrate": func(p bool) error { return ensureSchema(ctx, pool, false, 5*time.Minute, p) },
				"cyoda migrate": func(p bool) error {
					t.Setenv("CYODA_POSTGRES_ENTITY_PERIODS", map[bool]string{true: "true", false: "false"}[p])
					return RunMigrateWithDSN(ctx, dsn)
				},
			}
			for name, start := range starts {
				if err := start(tc.installed); err != nil {
					t.Errorf("%s in the installed mode: %v", name, err)
				}
				if err := start(!tc.installed); err == nil || err.Error() != tc.mismatch {
					t.Errorf("%s in the other mode: error = %v, want %s", name, err, tc.mismatch)
				}
			}
		})
	}
}

func TestStoreFactory_ModeFromDatabase(t *testing.T) {
	for name, installed := range map[string]bool{"with": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			pool := openPool(t, freshDatabase(t))
			if err := runMigrations(context.Background(), pool, defaultMigrateLockTimeout, installed); err != nil {
				t.Fatalf("migrate: %v", err)
			}
			cfg := defaultStoreConfig()
			cfg.EntityPeriods = !installed
			f := newTestStoreFactory(t, pool, cfg, newTenantKeys())
			f.InitTransactionManager(&defaultUUIDGenerator{})
			store, err := f.EntityStore(spi.WithUserContext(context.Background(), &spi.UserContext{Tenant: spi.Tenant{ID: "t"}}))
			if err != nil {
				t.Fatalf("EntityStore: %v", err)
			}
			if got := store.(*entityStore).periods; f.periods != installed || f.tm.periods != installed || got != installed {
				t.Errorf("periods: factory %v, transaction manager %v, entity store %v, want %v",
					f.periods, f.tm.periods, got, installed)
			}
		})
	}
}
