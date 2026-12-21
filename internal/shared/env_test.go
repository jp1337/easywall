package shared

import (
	"strings"
	"testing"
)

// lookup builds a fake environment from pairs, so a test never touches the
// real one and can run alongside its neighbours.
func lookup(pairs map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := pairs[k]
		return v, ok
	}
}

func TestApplyCoreEnv_SetsEveryVariable(t *testing.T) {
	var cfg CoreConfig
	_, err := applyEnv(&cfg, CoreConfig{}, CoreEnvVars, lookup(map[string]string{
		"EASYWALL_CORE_SOCKET_PATH": "/run/e.sock",
		"EASYWALL_CORE_DATA_DIR":    "/data",
		"EASYWALL_CORE_LOG_DIR":     "/logs",
	}))
	if err != nil {
		t.Fatalf("applyEnv: %v", err)
	}
	if cfg.SocketPath != "/run/e.sock" {
		t.Errorf("SocketPath = %q, want /run/e.sock", cfg.SocketPath)
	}
	if cfg.DataDir != "/data" {
		t.Errorf("DataDir = %q, want /data", cfg.DataDir)
	}
	if cfg.LogDir != "/logs" {
		t.Errorf("LogDir = %q, want /logs", cfg.LogDir)
	}
}

func TestApplyWebEnv_SetsEveryVariable(t *testing.T) {
	var cfg WebConfig
	_, err := applyEnv(&cfg, WebConfig{}, WebEnvVars, lookup(map[string]string{
		"EASYWALL_WEB_BIND_ADDR":             "0.0.0.0:9999",
		"EASYWALL_WEB_SOCKET_PATH":           "/run/w.sock",
		"EASYWALL_WEB_SSL_DIR":               "/ssl",
		"EASYWALL_WEB_DATA_DIR":              "/wdata",
		"EASYWALL_WEB_TLS_CERT":              "/c.pem",
		"EASYWALL_WEB_TLS_KEY":               "/k.pem",
		"EASYWALL_WEB_LANGUAGE":              "de",
		"EASYWALL_WEB_UPDATE_CHECK":          "false",
		"EASYWALL_WEB_DEMO_MODE":             "true",
		"EASYWALL_WEB_COUNTRY_LOOKUP":        "true",
		"EASYWALL_WEB_REQUIRE_SECOND_FACTOR": "true",
	}))
	if err != nil {
		t.Fatalf("applyEnv: %v", err)
	}
	if cfg.BindAddr != "0.0.0.0:9999" {
		t.Errorf("BindAddr = %q", cfg.BindAddr)
	}
	if cfg.SocketPath != "/run/w.sock" {
		t.Errorf("SocketPath = %q", cfg.SocketPath)
	}
	if cfg.SSLDir != "/ssl" {
		t.Errorf("SSLDir = %q", cfg.SSLDir)
	}
	if cfg.DataDir != "/wdata" {
		t.Errorf("DataDir = %q", cfg.DataDir)
	}
	if cfg.TLS.CertFile != "/c.pem" {
		t.Errorf("TLS.CertFile = %q", cfg.TLS.CertFile)
	}
	if cfg.TLS.KeyFile != "/k.pem" {
		t.Errorf("TLS.KeyFile = %q", cfg.TLS.KeyFile)
	}
	if cfg.Language != "de" {
		t.Errorf("Language = %q", cfg.Language)
	}
	if cfg.UpdateCheck == nil || *cfg.UpdateCheck {
		t.Errorf("UpdateCheck = %v, want pointer to false", cfg.UpdateCheck)
	}
	if !cfg.DemoMode {
		t.Error("DemoMode = false, want true")
	}
	if !cfg.CountryLookup {
		t.Error("CountryLookup = false, want true")
	}
	if !cfg.RequireSecondFactor {
		t.Error("RequireSecondFactor = false, want true")
	}
}

// An unset variable leaves the file's value alone; an empty one is unset too,
// so `-e EASYWALL_WEB_LANGUAGE=` cannot blank a language the file set.
//
// The default passed here matches the file's "de" on purpose. With a default
// that differed, "de" would already count as stored under the 2.12 precedence
// rule, and applyEnv would never reach present() at all — this test would
// keep passing even if present() stopped filtering an empty variable, because
// nothing here would call Set either way. Matching the default isolates the
// one thing this test means to guard.
func TestApplyWebEnv_UnsetAndEmptyLeaveTheFileValue(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset": {},
		"empty": {"EASYWALL_WEB_LANGUAGE": ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := WebConfig{Language: "de"}
			if _, err := applyEnv(&cfg, WebConfig{Language: "de"}, WebEnvVars, lookup(env)); err != nil {
				t.Fatalf("applyEnv: %v", err)
			}
			if cfg.Language != "de" {
				t.Errorf("Language = %q, want the file's de", cfg.Language)
			}
		})
	}
}

// A boolean nobody can parse stops the process. Falling back to the default
// would let EASYWALL_WEB_UPDATE_CHECK=yes contact GitHub while the operator
// believes they switched it off.
func TestApplyWebEnv_UnparseableBoolNamesTheVariableAndTheValue(t *testing.T) {
	var cfg WebConfig
	_, err := applyEnv(&cfg, WebConfig{}, WebEnvVars, lookup(map[string]string{
		"EASYWALL_WEB_UPDATE_CHECK": "yes",
	}))
	if err == nil {
		t.Fatal("want an error for EASYWALL_WEB_UPDATE_CHECK=yes, got nil")
	}
	for _, want := range []string{"EASYWALL_WEB_UPDATE_CHECK", "yes"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// `1`, `TRUE` and `t` are the same boolean as a stored `true` — strconv.
// ParseBool accepts all four. Provenance.Env must carry the canonical
// spelling, or the acceptance table's row 4 ("environment set, stored value
// identical: show 'set by the environment', no conflict to display") breaks
// for every spelling but the one that happens to match the file byte for
// byte: EASYWALL_WEB_TELEMETRY=1 against a stored `telemetry = true` would
// read as Env="1" != Stored="true", and the marker would draw a conflict (and
// a reset button that changes nothing) where the two values agree.
func TestApplyWebEnv_CanonicalisesABooleanEnvValueAgainstAMatchingStoredValue(t *testing.T) {
	for _, spelling := range []string{"1", "TRUE", "t", "true"} {
		t.Run(spelling, func(t *testing.T) {
			stored := true
			cfg := WebConfig{Telemetry: &stored}
			prov, err := applyEnv(&cfg, WebConfig{}, WebEnvVars, lookup(map[string]string{
				"EASYWALL_WEB_TELEMETRY": spelling,
			}))
			if err != nil {
				t.Fatalf("applyEnv: %v", err)
			}
			p, ok := prov["telemetry"]
			if !ok {
				t.Fatal("no provenance recorded for telemetry")
			}
			if p.Env != "true" {
				t.Errorf("Env = %q, want the canonical %q", p.Env, "true")
			}
			if p.Overridden() {
				t.Errorf("Overridden() = true for EASYWALL_WEB_TELEMETRY=%s against a stored `true`; want no conflict", spelling)
			}
		})
	}
}
