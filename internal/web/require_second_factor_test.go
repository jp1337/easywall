package web

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/jp1337/easywall/internal/shared"
)

// The requirement ships on, and a web.toml that predates the key keeps it: an
// absent bool decodes to false, which would drop the mandate on every upgrade.
func TestTheSecondFactorIsRequiredUnlessSwitchedOff(t *testing.T) {
	load := func(body string) bool {
		t.Helper()
		cfg, err := LoadConfig(writeTempConfig(t, body))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		return cfg.RequireSecondFactor
	}
	if !shared.WebDefault().RequireSecondFactor || !load(`bind_addr = "127.0.0.1:1"`) {
		t.Error("a web.toml without require_second_factor does not require one")
	}
	if load("require_second_factor = false\n") {
		t.Error("require_second_factor = false still requires one")
	}
	t.Setenv("EASYWALL_WEB_REQUIRE_SECOND_FACTOR", "false")
	if load("require_second_factor = true\n") {
		t.Error("EASYWALL_WEB_REQUIRE_SECOND_FACTOR=false did not lift the requirement")
	}
}

func TestWithoutTheRequirementThePasswordAloneOpensTheInterface(t *testing.T) {
	s := newFactorTestServer(t, "", 0, false)
	s.cfg.RequireSecondFactor = false
	if rec := getAuthenticated(t, s, "/ports"); rec.Header().Get("X-Easywall-Gate") != "" || rec.Code != http.StatusOK {
		t.Errorf("/ports answered %d, gate %q", rec.Code, rec.Header().Get("X-Easywall-Gate"))
	}
	if s.passwordPage(nil, nil).MustEnrol {
		t.Error("/password still tells the operator to enrol a factor")
	}
}

// Lifting the requirement must not silently drop a factor somebody enrolled.
func TestWithoutTheRequirementAnEnrolledFactorIsStillAskedFor(t *testing.T) {
	s := newFactorTestServer(t, "JBSWY3DPEHPK3PXP", 0, false)
	s.cfg.RequireSecondFactor = false
	rec := doFormRequest(s, "POST", "/login", "username=admin&password="+urlEncode(testPassword))
	assertRedirect(t, rec, "/login/verify")
}

func TestWithoutTheRequirementTheLastTOTPCanBeSwitchedOff(t *testing.T) {
	s := newFactorTestServer(t, "", 0, false)
	s.cfg.RequireSecondFactor = false
	if err := s.cfg.SaveTOTP("JBSWY3DPEHPK3PXP", []string{"hash"}); err != nil {
		t.Fatal(err)
	}
	s.postAuthed(t, "/password/2fa/disable", map[string]string{"current_password": testPassword}).Body.Close()
	if s.cfg.TOTPSecret() != "" {
		t.Error("the last factor could not be switched off")
	}
	// Left behind, they would keep the next enrolment from minting new ones.
	if n := len(s.cfg.RecoveryCodes()); n != 0 {
		t.Errorf("%d recovery codes outlived the last factor", n)
	}
}

func TestWithoutTheRequirementTheLastPasskeyCanBeRemoved(t *testing.T) {
	s := newPasskeyTestServer(t, withHostname("firewall.example.org"))
	s.cfg.RequireSecondFactor = false
	id := enrolPasskey(t, s, "the only one")
	if err := s.cfg.SaveRecoveryCodes([]string{"hash"}); err != nil {
		t.Fatal(err)
	}
	s.postAuthed(t, "/password/passkey/remove", map[string]string{
		"id":               base64.RawURLEncoding.EncodeToString(id),
		"current_password": testPassword,
	}).Body.Close()
	if n := s.factorCount(); n != 0 {
		t.Errorf("factorCount() = %d, want 0", n)
	}
	if n := len(s.cfg.RecoveryCodes()); n != 0 {
		t.Errorf("%d recovery codes outlived the last factor", n)
	}
}

// An unreadable passkeys.json still counts as a factor at sign-in, so removing
// the working one would lock the operator out.
func TestWithoutTheRequirementAnUnreadableStoreStillBlocksRemoval(t *testing.T) {
	s := newFactorTestServer(t, "JBSWY3DPEHPK3PXP", 0, false)
	s.cfg.RequireSecondFactor = false
	s.passkeys.corrupt = true
	if s.mayRemoveFactor() {
		t.Error("the working factor may be removed beside an unreadable passkey store")
	}
}

func TestWithoutTheRequirementTheWizardFinishesOnThePassword(t *testing.T) {
	for name, tc := range map[string]struct {
		core  shared.Response
		flash string
	}{
		"staged":     {successResp(shared.NetworkSettings{}), "firstrun_done"},
		"not staged": {errorRespFor("no"), "firstrun_account_choices_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := newFakeCore(t)
			fc.SetDefaultResponse(tc.core)
			s := newFirstRunTestServer(t, fc)
			s.cfg.RequireSecondFactor = false
			form := "username=admin&ssh_port=22&password=" + urlEncode(testPassword) +
				"&password_confirm=" + urlEncode(testPassword)

			if doFormRequest(s, "POST", "/firstrun", form); !s.cfg.IsFirstRun() {
				t.Fatal("an account was created without the setup token")
			}
			rec := doFormRequest(s, "POST", "/firstrun", form+withSetupToken)
			assertRedirect(t, rec, "/login")
			if s.cfg.IsFirstRun() || s.cfg.TOTPEnabled() || len(s.cfg.RecoveryCodes()) != 0 {
				t.Error("want an account with a password and no factor")
			}
			body := doRequest(s, "GET", "/login", nil, lastCookiePerName(rec.Result().Cookies())...).Body.String()
			if want := localeStrings(t, "en")[tc.flash]; !strings.Contains(body, want) {
				t.Errorf("/login does not say %q", want)
			}
		})
	}
}
