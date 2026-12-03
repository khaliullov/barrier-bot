package config_test

import (
	"os"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/khaliullov/barrier-bot/internal/config"
)

func TestMigrateTelegramIDZero(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "config_migrate_*.toml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpFile.Name())

	// Write a config with user_id = 0
	initialTOML := `
telegram_token = "dummy"
master_admin_id = 12345

[[users]]
  telegram_id = 0
  username = "Ravil_Gafurov"
  full_name = "Равиль"

[[accesses]]
  id = "0_+79278087258_12345"
  user_id = 0
  barrier_id = "+79278087258"
  type = "USER"

[[administrators]]
  user_id = 0
  barrier_id = "+79278087258"
  role = "BARRIER_ADMIN"
`
	if err := os.WriteFile(tmpFile.Name(), []byte(initialTOML), 0644); err != nil {
		t.Fatal(err)
	}
	tmpFile.Close()

	mgr, err := config.NewManager(tmpFile.Name())
	if err != nil {
		t.Fatal(err)
	}

	cfg := mgr.Config()
	if len(cfg.Users) != 1 {
		t.Fatalf("expected 1 user, got %d", len(cfg.Users))
	}
	if cfg.Users[0].TelegramID >= 0 {
		t.Fatalf("expected user with TelegramID 0 to be migrated to a negative ID, got %d", cfg.Users[0].TelegramID)
	}

	migratedID := cfg.Users[0].TelegramID
	if len(cfg.Accesses) != 1 || cfg.Accesses[0].UserID != migratedID {
		t.Fatalf("expected access user_id to be migrated to %d, got %+v", migratedID, cfg.Accesses)
	}
	if len(cfg.Admins) != 1 || cfg.Admins[0].UserID != migratedID {
		t.Fatalf("expected admin user_id to be migrated to %d, got %+v", migratedID, cfg.Admins)
	}
}

func TestCleanupExpiredAccesses(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "config_cleanup_*.toml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	mgr, err := config.NewManager(tmpFile.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Add an active access, an expired access, and a perpetual access
	err = mgr.Update(func(cfg *config.Config) {
		cfg.Accesses = []config.Access{
			{
				ID:        "acc_active",
				UserID:    101,
				BarrierID: "+79991112233",
				ExpiresAt: time.Now().Add(24 * time.Hour),
			},
			{
				ID:        "acc_expired",
				UserID:    102,
				BarrierID: "+79991112233",
				ExpiresAt: time.Now().Add(-1 * time.Hour),
			},
			{
				ID:        "acc_perm",
				UserID:    103,
				BarrierID: "+79991112233",
				ExpiresAt: time.Time{},
			},
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := mgr.Config()
	if len(cfg.Accesses) != 2 {
		t.Fatalf("expected 2 active accesses after cleanup, got %d", len(cfg.Accesses))
	}

	for _, a := range cfg.Accesses {
		if a.ID == "acc_expired" {
			t.Fatalf("expired access was not cleaned up")
		}
	}
}

func TestSIPConfigAndExampleRoundTrip(t *testing.T) {
	var exCfg struct {
		SIP config.SIPConfig `toml:"sip"`
	}
	if _, err := toml.DecodeFile("../../config.example.toml", &exCfg); err != nil {
		t.Fatalf("failed to load config.example.toml [sip]: %v", err)
	}
	if exCfg.SIP.UserAgent != "eMotion_Android/9_OS_4.1.6 (belle-sip/1.6.3)" {
		t.Fatalf("unexpected example user_agent: %q", exCfg.SIP.UserAgent)
	}
	auto, _, err := exCfg.SIP.RegisterInterval.Parse()
	if err != nil || auto != config.RegisterModeAuto {
		t.Fatalf("expected example register_interval to parse as auto, got mode=%v err=%v", auto, err)
	}

	tests := []struct {
		name         string
		toml         string
		wantMode     config.RegisterMode
		wantInterval time.Duration
		wantErr      bool
	}{
		{
			name:         "omitted defaults to 120s",
			toml:         "[sip]\nhost = \"multifon.ru\"\n",
			wantMode:     config.RegisterModeFixed,
			wantInterval: 120 * time.Second,
		},
		{
			name:         "auto string",
			toml:         "[sip]\nregister_interval = \"auto\"\n",
			wantMode:     config.RegisterModeAuto,
			wantInterval: 0,
		},
		{
			name:         "asis string",
			toml:         "[sip]\nregister_interval = \"asis\"\n",
			wantMode:     config.RegisterModeAsIs,
			wantInterval: 0,
		},
		{
			name:         "as-is string",
			toml:         "[sip]\nregister_interval = \"as-is\"\n",
			wantMode:     config.RegisterModeAsIs,
			wantInterval: 0,
		},
		{
			name:         "integer seconds",
			toml:         "[sip]\nregister_interval = 180\n",
			wantMode:     config.RegisterModeFixed,
			wantInterval: 180 * time.Second,
		},
		{
			name:         "duration string",
			toml:         "[sip]\nregister_interval = \"3m\"\n",
			wantMode:     config.RegisterModeFixed,
			wantInterval: 3 * time.Minute,
		},
		{
			name:    "invalid value",
			toml:    "[sip]\nregister_interval = \"never\"\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpFile, err := os.CreateTemp("", "config_sip_*.toml")
			if err != nil {
				t.Fatal(err)
			}
			defer os.Remove(tmpFile.Name())

			if err := os.WriteFile(tmpFile.Name(), []byte(tc.toml), 0644); err != nil {
				t.Fatal(err)
			}
			tmpFile.Close()

			mgr, err := config.NewManager(tmpFile.Name())
			if err != nil {
				t.Fatalf("NewManager failed: %v", err)
			}

			mode, interval, err := mgr.Config().SIP.RegisterInterval.Parse()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected parse error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if mode != tc.wantMode || interval != tc.wantInterval {
				t.Fatalf("got mode=%v interval=%v, want mode=%v interval=%v", mode, interval, tc.wantMode, tc.wantInterval)
			}

			// Verify round-trip save & reload preserves SIP fields
			if err := mgr.Update(func(c *config.Config) {
				c.SIP.UserAgent = "CustomUA/1.0"
			}); err != nil {
				t.Fatalf("Update failed: %v", err)
			}
			mgr2, err := config.NewManager(tmpFile.Name())
			if err != nil {
				t.Fatalf("Reload failed: %v", err)
			}
			if mgr2.Config().SIP.UserAgent != "CustomUA/1.0" {
				t.Fatalf("UserAgent not preserved: %q", mgr2.Config().SIP.UserAgent)
			}
			mode2, interval2, err := mgr2.Config().SIP.RegisterInterval.Parse()
			if err != nil || mode2 != tc.wantMode || interval2 != tc.wantInterval {
				t.Fatalf("round-trip mismatch: mode=%v interval=%v err=%v", mode2, interval2, err)
			}
		})
	}
}
