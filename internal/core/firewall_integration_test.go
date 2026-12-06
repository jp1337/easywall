//go:build integration

package core

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/jp1337/easywall/internal/shared"
)

// ---------------------------------------------------------------------------
// NewFirewall
// ---------------------------------------------------------------------------

func TestIntegration_NewFirewall(t *testing.T) {
	// Confirm nftables is available before attempting NewFirewall.
	m := newIntegrationManager(t)
	defer func() {
		m.conn.DelTable(&nftables.Table{Name: tableName, Family: nftables.TableFamilyINet})
		_ = m.conn.Flush()
	}()

	cfg := newTestConfig(t)
	fw, err := NewFirewall(cfg)
	if err != nil {
		t.Fatalf("NewFirewall: %v", err)
	}
	if fw == nil {
		t.Fatal("expected non-nil Firewall")
	}
	// Clean up the table created by NewFirewall's internal NftablesManager.
	defer func() {
		fw.nft.conn.DelTable(&nftables.Table{Name: tableName, Family: nftables.TableFamilyINet})
		_ = fw.nft.conn.Flush()
	}()
}

// ---------------------------------------------------------------------------
// Firewall.Apply — full lifecycle with real nftables connection
// ---------------------------------------------------------------------------

// newTestFirewallWithRealNft creates a Firewall backed by a real NftablesManager
// so that Apply can actually flush rules to the (isolated) kernel.
func newTestFirewallWithRealNft(t *testing.T) *Firewall {
	t.Helper()
	m := newIntegrationManager(t)
	cfg := newTestConfig(t)

	store, err := NewRulesStore(cfg.RulesPath())
	if err != nil {
		t.Fatalf("NewRulesStore: %v", err)
	}

	return &Firewall{
		cfg:        cfg,
		nft:        m,
		rules:      store,
		usage:      NewUsageStore(cfg.UsagePath()),
		acceptance: NewAcceptance(cfg.AcceptanceDuration()),
	}
}

// acceptOnceOpen confirms the next window as soon as it is open. Accept is a
// no-op until Start has run, so a fixed sleep before it races the work apply
// does before the window opens (counter read, backup, snapshot, promote): when
// that took longer than the sleep on a loaded CI runner, the accept was lost,
// the window ran its full 30 s and rolled back, and the test went on from an
// unconfirmed state.
func acceptOnceOpen(fw *Firewall) {
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !fw.Accept(); {
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func TestIntegration_Firewall_Apply_Accepted(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)

	_ = fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "443", Description: "HTTPS"}})

	acceptOnceOpen(fw)

	if err := fw.Apply("integration-test"); err != nil {
		t.Fatalf("Firewall.Apply: %v", err)
	}

	// After acceptance, LastApply must be set.
	status := fw.Status()
	if status.LastApply == "" {
		t.Error("expected LastApply to be set after a successful accepted Apply")
	}
	// accepted, not idle. This asserted idle until 2.25.1, which pinned the
	// defect rather than the contract: apply reset the outcome to idle as it
	// returned, so accepted and rolled_back were visible for milliseconds and
	// the web notifier — polling every 15 s — never saw either. The outcome
	// stands until the next apply.
	if status.Acceptance != shared.AcceptanceAccepted {
		t.Errorf("expected accepted after completion, got %s", status.Acceptance)
	}
	// Confirmed, so no longer provisional: a restart now must keep this set.
	if _, err := os.Stat(fw.cfg.UnconfirmedMarkerPath()); !os.IsNotExist(err) {
		t.Errorf("the unconfirmed marker survived the confirmation (stat: %v)", err)
	}
}

func TestIntegration_Firewall_Apply_Timeout_Rollback(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	// Very short acceptance window so the test doesn't block long.
	fw.cfg.Acceptance.Duration = 1 // 1 second
	fw.acceptance = NewAcceptance(fw.cfg.AcceptanceDuration())

	_ = fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "80"}})

	// Do NOT call Accept — the window should time out and roll back.
	err := fw.Apply("integration-test")
	if err != nil {
		t.Fatalf("Apply should return nil on timeout rollback, got: %v", err)
	}

	// After rollback the staged and current rules should reflect the backup state.
	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatal(err)
	}
	// Current should have been rolled back to the (empty) backup.
	if len(state.Current.TCP) != 0 {
		t.Errorf("expected empty current rules after rollback, got %+v", state.Current.TCP)
	}
	// And the outcome is still there to be read after Apply returned.
	if st := fw.Status(); st.Acceptance != shared.AcceptanceRolledBack || st.AcceptanceReason != ReasonTimeout {
		t.Errorf("status after a timed-out apply = %s/%q, want rolled_back/%q",
			st.Acceptance, st.AcceptanceReason, ReasonTimeout)
	}
	if _, err := os.Stat(fw.cfg.UnconfirmedMarkerPath()); !os.IsNotExist(err) {
		t.Errorf("the unconfirmed marker survived the rollback (stat: %v)", err)
	}
}

// The core dies inside an open window, and starts again.
//
// Measured before the fix, in a network namespace: the restarted core's boot
// restore put `tcp dport 443` into the kernel and nothing for 22 — the set the
// window was judging, enforced with no window, for good. Built here the way it
// happens: a real apply, stopped mid-window by abandoning the process's state,
// and a fresh Firewall over the same data directory doing the boot restore.
func TestIntegration_CoreDiesInsideTheWindow_RestartRestoresTheConfirmedSet(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)

	_ = fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22", Description: "SSH", SSH: true}})
	acceptOnceOpen(fw)
	if err := fw.Apply("integration-test"); err != nil {
		t.Fatal(err)
	}

	_ = fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "443"}})
	done := make(chan struct{})
	go func() { _ = fw.Apply("integration-test"); close(done) }()
	defer func() { fw.acceptance.Cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for fw.Status().Acceptance != shared.AcceptancePending || !fw.nft.Enforcing() {
		if time.Now().After(deadline) {
			t.Fatal("the second apply never opened its window")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // past the kernel write

	restarted, err := NewFirewall(fw.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.RestoreCurrent(RestoreReasonBoot); err != nil {
		t.Fatalf("boot restore: %v", err)
	}

	out, err := exec.Command("nft", "list", "chain", "inet", tableName, "input").CombinedOutput()
	if err != nil {
		t.Fatalf("nft list: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "dport 22 ") || strings.Contains(string(out), "dport 443 ") {
		t.Errorf("after the restart the kernel should hold the confirmed 22 and not the "+
			"unconfirmed 443:\n%s", out)
	}
	if st := restarted.Status(); st.Acceptance != shared.AcceptanceRolledBack || st.AcceptanceReason != ReasonCoreStopped {
		t.Errorf("restarted status = %s/%q, want rolled_back/%q", st.Acceptance, st.AcceptanceReason, ReasonCoreStopped)
	}
}

func TestIntegration_Firewall_Apply_SnapshotSaved(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)

	acceptOnceOpen(fw)

	if err := fw.Apply("integration-test"); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// A snapshot file should have been written to LogDir.
	entries, err := listDir(t, fw.cfg.LogDir)
	if err != nil {
		t.Fatalf("list LogDir: %v", err)
	}
	if len(entries) == 0 {
		t.Error("expected at least one snapshot file in LogDir after Apply")
	}
}

func listDir(t *testing.T, dir string) ([]string, error) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

// ---------------------------------------------------------------------------
// addFinalLog — requires LogBlocked = true
// ---------------------------------------------------------------------------

func TestIntegration_Apply_FinalLog_AddsRule(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	opts := shared.FirewallOptions{
		LogBlocked:      true,
		LogBlockedLimit: 30,
	}
	applyEmpty(t, m, opts)
	count := ruleCount(t, m, "input")

	if count != base+1 {
		t.Errorf("LogBlocked: expected %d rules (base+1), got %d", base+1, count)
	}
}

func TestIntegration_Apply_FinalLog_DefaultLimit(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	// LogBlockedLimit = 0 should fall back to default (60).
	applyEmpty(t, m, shared.FirewallOptions{LogBlocked: true, LogBlockedLimit: 0})
	count := ruleCount(t, m, "input")

	if count != base+1 {
		t.Errorf("expected %d rules with default log limit, got %d", base+1, count)
	}
}

// ---------------------------------------------------------------------------
// addCIDRAccept IPv6 path (Docker custom network with IPv6 CIDR)
// ---------------------------------------------------------------------------

func TestIntegration_Apply_Docker_IPv6CIDR(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	docker := shared.DockerConfig{
		Enabled:             true,
		AllowBridgeNetworks: false,
		CustomNetworks:      []string{"fd00::/8"},
	}
	if err := m.Apply(emptyState(), shared.FirewallOptions{}, shared.NetworkSettings{Docker: docker}); err != nil {
		t.Fatalf("Apply with IPv6 Docker CIDR: %v", err)
	}

	// IPv6 CIDR accept rule should be added.
	count := ruleCount(t, m, "input")
	if count != base+1 {
		t.Errorf("expected %d rules (base + 1 IPv6 Docker CIDR), got %d", base+1, count)
	}
}

func TestIntegration_Apply_Docker_IPv4CustomNetwork(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	docker := shared.DockerConfig{
		Enabled:             true,
		AllowBridgeNetworks: false,
		CustomNetworks:      []string{"192.168.100.0/24", "172.20.0.0/16"},
	}
	if err := m.Apply(emptyState(), shared.FirewallOptions{}, shared.NetworkSettings{Docker: docker}); err != nil {
		t.Fatalf("Apply with Docker custom networks: %v", err)
	}

	count := ruleCount(t, m, "input")
	if count != base+2 {
		t.Errorf("expected %d rules (base + 2 Docker CIDRs), got %d", base+2, count)
	}
}

// ---------------------------------------------------------------------------
// cidrDropMatch IPv6 CIDR path (blocklist with IPv6 CIDR)
// ---------------------------------------------------------------------------

func TestIntegration_Apply_Blocklist_IPv6CIDR(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	state := emptyState()
	state.Current.Blocklist = []string{"2001:db8::/32"}
	if err := m.Apply(state, shared.FirewallOptions{}, shared.NetworkSettings{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// IPv6 CIDR drop rule should be added.
	count := ruleCount(t, m, "input")
	if count != base+1 {
		t.Errorf("expected %d rules (base + 1 IPv6 CIDR blocklist), got %d", base+1, count)
	}
}

// ---------------------------------------------------------------------------
// addAllowlistRule plain IPv4/IPv6 paths
// ---------------------------------------------------------------------------

func TestIntegration_Apply_Allowlist_PlainIPv4(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	// Plain IPv4 address (not CIDR) exercises the ip4 != nil branch.
	state := emptyState()
	state.Current.Allowlist = []string{"10.0.0.1", "192.168.1.100"}
	if err := m.Apply(state, shared.FirewallOptions{}, shared.NetworkSettings{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	count := ruleCount(t, m, "input")
	if count != base+2 {
		t.Errorf("expected %d rules (base + 2 plain IPv4 allowlist), got %d", base+2, count)
	}
}

func TestIntegration_Apply_Allowlist_PlainIPv6(t *testing.T) {
	m := newIntegrationManager(t)
	base := baseInputRules(t, m)

	state := emptyState()
	state.Current.Allowlist = []string{"2001:db8::1"}
	if err := m.Apply(state, shared.FirewallOptions{}, shared.NetworkSettings{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// IPv6 single-address accept rule should be added.
	count := ruleCount(t, m, "input")
	if count != base+1 {
		t.Errorf("expected %d rules (base + 1 IPv6 allowlist), got %d", base+1, count)
	}
}

// ---------------------------------------------------------------------------
// detectDockerBridges — create a real "docker0" dummy interface in the netns
// ---------------------------------------------------------------------------

func TestIntegration_DetectDockerBridges_WithInterface(t *testing.T) {
	// Create a dummy interface named docker0 with a Docker-range address.
	// Since we're running inside an isolated network namespace (TestMain),
	// this does not affect the host system at all.
	setup := [][]string{
		{"ip", "link", "add", "docker0", "type", "dummy"},
		{"ip", "addr", "add", "172.17.0.1/16", "dev", "docker0"},
		{"ip", "link", "set", "docker0", "up"},
	}
	for _, args := range setup {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Skipf("cannot set up docker0 interface: %v — %s", err, out)
		}
	}
	t.Cleanup(func() {
		exec.Command("ip", "link", "del", "docker0").Run() //nolint:errcheck
	})

	cidrs := detectDockerBridges()
	if len(cidrs) == 0 {
		t.Error("expected at least one CIDR from docker0 interface")
	}
	found := false
	for _, cidr := range cidrs {
		if cidr == "172.17.0.0/16" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected 172.17.0.0/16 in detected bridges, got: %v", cidrs)
	}
}

// ---------------------------------------------------------------------------
// NewDaemon + Daemon.Start lifecycle
// ---------------------------------------------------------------------------

func TestIntegration_NewDaemon_Start_Stop(t *testing.T) {
	// Confirm nftables is reachable before creating the daemon (NewDaemon → NewFirewall).
	_ = newIntegrationManager(t)

	cfg := newTestConfig(t)

	d, err := NewDaemon(cfg)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	// Start the daemon in a goroutine — it blocks until Stop is called.
	errCh := startDaemonGoroutine(d)

	// Wait for the socket to appear (Start calls net.Listen and then loops on Accept).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(cfg.SocketPath); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(cfg.SocketPath); err != nil {
		t.Fatalf("socket not created by Start: %v", err)
	}

	// Send a real GetStatus command to the running daemon over the socket.
	conn, err := net.DialTimeout("unix", cfg.SocketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial daemon socket: %v", err)
	}
	cmd := shared.Command{Type: shared.CmdGetStatus}
	out, _ := json.Marshal(cmd)
	_, _ = conn.Write(out)
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	respData := make([]byte, 4096)
	n, _ := conn.Read(respData)
	conn.Close()

	var resp shared.Response
	if err := json.Unmarshal(respData[:n], &resp); err != nil {
		t.Fatalf("parse daemon response: %v", err)
	}
	if !resp.Success {
		t.Errorf("GetStatus returned failure: %s", resp.Error)
	}

	// Stop the daemon gracefully and verify Start returned nil.
	d.Stop()
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return within 5s after Stop")
	}
}

// ---------------------------------------------------------------------------
// The acceptance switch
// ---------------------------------------------------------------------------

// acceptance.enabled sits on the system settings page, is documented as
// "Off — an apply is final. There is no automatic way back", and was read by
// nothing until 2.5.0. The window opened either way, so an operator who
// switched it off — on a machine they can physically reach, which is exactly
// who the setting is for — still had the change rolled back under them.
//
// This has to run against a real kernel: with no netlink connection Apply
// fails before it ever reaches the acceptance step, so a unit test would pass
// whatever the branch did.
func TestIntegration_Apply_AcceptanceDisabled_ReturnsWithoutWaiting(t *testing.T) {
	m := newIntegrationManager(t)
	cfg := newTestConfig(t)
	cfg.Acceptance.Enabled = false
	cfg.Acceptance.Duration = 3600 // an hour, if a window were opened

	store, err := NewRulesStore(cfg.RulesPath())
	if err != nil {
		t.Fatalf("NewRulesStore: %v", err)
	}
	fw := &Firewall{
		cfg:        cfg,
		nft:        m,
		rules:      store,
		usage:      NewUsageStore(cfg.UsagePath()),
		acceptance: NewAcceptance(cfg.AcceptanceDuration()),
	}
	if err := store.SaveStaged("tcp", []shared.PortRule{{Port: "8080"}}); err != nil {
		t.Fatalf("SaveStaged: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- fw.Apply("test") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Apply is waiting for a confirmation the operator switched off")
	}

	if got := fw.acceptance.Status(); got == shared.AcceptancePending {
		t.Errorf("acceptance status is %q; no window should have opened", got)
	}

	// The rules must be live, not rolled back.
	state, err := store.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if len(state.Current.TCP) != 1 || state.Current.TCP[0].Port != "8080" {
		t.Errorf("the applied rule did not survive: %+v", state.Current.TCP)
	}
	if fw.Status().LastApply == "" {
		t.Error("an apply that needs no confirmation is still an apply; " +
			"it must set the last-applied time")
	}
}

// And with the switch on, the window really does open.
func TestIntegration_Apply_AcceptanceEnabled_OpensTheWindow(t *testing.T) {
	m := newIntegrationManager(t)
	cfg := newTestConfig(t)
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 30

	store, err := NewRulesStore(cfg.RulesPath())
	if err != nil {
		t.Fatalf("NewRulesStore: %v", err)
	}
	fw := &Firewall{
		cfg:        cfg,
		nft:        m,
		rules:      store,
		usage:      NewUsageStore(cfg.UsagePath()),
		acceptance: NewAcceptance(cfg.AcceptanceDuration()),
	}

	done := make(chan error, 1)
	go func() { done <- fw.Apply("test") }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fw.acceptance.Status() == shared.AcceptancePending {
			fw.Accept()
			<-done
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no acceptance window opened, although the switch is on")
}

// Stopping the daemon while an acceptance window is open must roll the rules
// back, not abandon them. A package upgrade or a systemctl restart in the two
// minutes after an apply is an ordinary event, and it used to make an
// unconfirmed rule set permanent.
func TestIntegration_StopDuringAnOpenWindowRollsBack(t *testing.T) {
	// A real netlink manager: with the stub, Apply fails before it ever reaches
	// the acceptance window, and the test would pass without exercising it.
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 3600 // long enough that only the cancel can end it

	d := &Daemon{cfg: cfg, firewall: fw, quit: make(chan struct{})}

	// Stage a change so the rollback has something visible to undo.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "4711"}}); err != nil {
		t.Fatalf("SaveStaged: %v", err)
	}

	resp := d.dispatch(shared.Command{Type: shared.CmdApplyRules})
	if !resp.Success {
		t.Fatalf("apply was not started: %s", resp.Error)
	}

	// Wait for the window to actually open before stopping.
	deadline := time.Now().Add(5 * time.Second)
	for fw.acceptance.Status() != shared.AcceptancePending {
		if time.Now().After(deadline) {
			t.Fatal("the acceptance window never opened")
		}
		time.Sleep(10 * time.Millisecond)
	}

	stopped := make(chan struct{})
	go func() { d.Stop(); close(stopped) }()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop blocked on the open acceptance window instead of ending it")
	}

	// The status is reset to idle at the end of the cycle, so the thing to
	// assert is the effect: the unconfirmed change must be gone.
	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	for _, r := range state.Current.TCP {
		if r.Port == "4711" {
			t.Error("the unconfirmed rule is still current; the rollback did not run")
		}
	}
}

// The end-to-end version of the promise the apply-flow diagram makes on four
// pages: after a window expires, the previous rules are back and nothing staged
// was lost. Losing the edits is worst exactly here — the operator has just been
// cut off by a bad rule and has to redo the work over a link they have proved
// is fragile.
func TestIntegration_RollbackKeepsTheStagedEdits(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 10 // the minimum; the test cancels rather than waits

	// A working set, applied and confirmed.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22"}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		fw.Accept()
	}()
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// The edit that will be rolled back.
	edits := []shared.PortRule{{Port: "22"}, {Port: "8443", Description: "the work"}}
	if err := fw.rules.SaveStaged("tcp", edits); err != nil {
		t.Fatal(err)
	}

	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		fw.acceptance.Cancel() // stands in for "nobody confirmed"
	}()
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("second apply: %v", err)
	}

	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Current.TCP) != 1 || state.Current.TCP[0].Port != "22" {
		t.Errorf("the enforced set must be the previous one: %+v", state.Current.TCP)
	}
	if len(state.Staged.TCP) != 2 {
		t.Fatalf("the staged edits must survive the rollback: %+v", state.Staged.TCP)
	}
	if state.Staged.TCP[1].Description != "the work" {
		t.Errorf("the staged edit lost its content: %+v", state.Staged.TCP[1])
	}

	// The kernel must be back on the previous set too.
	rs := ruleset(t)
	mustAcceptPort(t, "tcp dport 22", "the previous rule is enforced again")
	mustNotContain(t, rs, "tcp dport 8443", "the rolled-back rule must be gone from the kernel")
}

// The snapshot follows the kernel. Every place nft.Apply succeeds records the
// configuration that went in with the rules, because "what is live" is otherwise
// unknowable — the options and the network settings are in this daemon's config
// file, which changes without the kernel changing.
func TestIntegration_AppliedConfigIsRecordedWhereverTheKernelIsWritten(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	// Apply blocks for the whole acceptance window unless it is switched off;
	// this test cares about what got recorded, not about the confirmation flow.
	cfg.Acceptance.Enabled = false

	if _, err := os.Stat(cfg.AppliedConfigPath()); !os.IsNotExist(err) {
		t.Fatalf("a fresh data directory already has a snapshot: %v", err)
	}

	// An upgrade is a configured host by definition, and RestoreCurrent only
	// writes on one — see TestRestoreCurrent_DoesNotEnforceAnInstallationNobodyConfigured.
	configureTestFirewall(t, fw)

	// The restore path, which is what an upgrade to 2.10 runs at the first
	// service start.
	if err := fw.RestoreCurrent(RestoreReasonBoot); err != nil {
		t.Fatalf("RestoreCurrent: %v", err)
	}
	res, err := readAppliedConfig(cfg.AppliedConfigPath())
	if err != nil || !res.Recorded {
		t.Fatalf("a restore did not record the configuration: recorded=%v err=%v", res.Recorded, err)
	}

	// The apply path, with the configuration changed underneath it: the snapshot
	// must hold the new value, not the one the restore wrote.
	opts := cfg.FirewallOptions()
	opts.Fragments = !opts.Fragments
	if err := cfg.SaveFirewallOptions(opts); err != nil {
		t.Fatal(err)
	}
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	res, err = readAppliedConfig(cfg.AppliedConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if drift := shared.DiffConfig(res.Config, shared.AppliedConfig{
		Firewall: cfg.FirewallOptions(), Network: cfg.NetworkSettings(),
	}); len(drift) != 0 {
		t.Errorf("after an apply the snapshot still disagrees with the live config: %v", drift)
	}
	if fw.Status().HasPending {
		t.Error("an apply that just recorded its own configuration still reports a pending change")
	}

	// The rollback path — the site with the panic subtlety, and therefore the
	// one most worth a real kernel. An apply is started and its window is
	// cancelled rather than confirmed, so rollback runs and puts the previous
	// rules back. The configuration is changed again *while the window is
	// open*, after the ordinary apply step above has already written and
	// recorded its own value.
	//
	// This asserted the opposite until the sweep of 2026-10: that the rollback
	// recorded the live configuration, the one changed during the window. That
	// was the defect, pinned — the rollback rebuilt the table with an option the
	// operator had never confirmed, and /apply then said nothing was pending.
	// The rollback now goes back to the configuration in force before this
	// apply (what the step above recorded), records that, and the change made
	// during the window stays configured and shows as pending.
	beforeRollback, err := readAppliedConfig(cfg.AppliedConfigPath())
	if err != nil || !beforeRollback.Recorded {
		t.Fatalf("no snapshot before the rollback: recorded=%v err=%v", beforeRollback.Recorded, err)
	}
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = shared.AcceptanceDurationMin // short; the test cancels rather than waits

	// saveErrCh, not t.Errorf, from this goroutine: t.Errorf on a *testing.T
	// whose test function has already returned panics, and Apply returning
	// early — a Fatalf above it, a timeout — would race this goroutine against
	// exactly that. Buffered so the goroutine never blocks on a channel nobody
	// reads.
	saveErrCh := make(chan error, 1)
	rolledBack := cfg.FirewallOptions()
	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		rolledBack.Fragments = !rolledBack.Fragments
		saveErrCh <- cfg.SaveFirewallOptions(rolledBack)
		fw.acceptance.Cancel() // stands in for "nobody confirmed"
	}()

	if err := fw.Apply("test"); err != nil {
		t.Fatalf("Apply (to be rolled back): %v", err)
	}
	if saveErr := <-saveErrCh; saveErr != nil {
		t.Errorf("SaveFirewallOptions during the open window: %v", saveErr)
	}

	res, err = readAppliedConfig(cfg.AppliedConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if drift := shared.DiffConfig(res.Config, beforeRollback.Config); len(drift) != 0 {
		t.Errorf("after a rollback the snapshot is not the configuration in force before the apply: %v", drift)
	}
	if got := cfg.FirewallOptions().Fragments; got != rolledBack.Fragments {
		t.Errorf("the rollback discarded the configured change: fragments=%v, want %v", got, rolledBack.Fragments)
	}
	if !fw.Status().HasPending {
		t.Error("a rolled-back option change is not reported as pending")
	}
}

// ---------------------------------------------------------------------------
// Task 11: apply's window, against a real kernel
// ---------------------------------------------------------------------------

// The window is open while the kernel holds the rules, not only after the
// bookkeeping finishes. Asserted from the outside — Status() is what the
// interface reads — so it survives a refactor of apply's internals.
//
// With a stub NftablesManager this cannot be exercised at all: nft.Apply
// fails immediately and the code never reaches the kernel-write step whose
// ordering relative to acceptance.Start is exactly what this test is about.
//
// It failed about once in fifteen CI runs until 2.21.1, and that was written
// off here as an unavoidable transient. It was a bug in Status(): it read the
// window before asking the kernel, and the kernel query queues on the nft
// mutex that nft.Apply holds for the whole write, so one call could pair an
// Idle from before Start with a table from after the write — 42 failures in
// 2000 runs at GOMAXPROCS=1. Status() now reads the kernel first; see the
// comment there. A failure here is a finding again, not noise.
func TestIntegration_TheWindowIsOpenWhileTheRulesAreLive(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	fw.cfg.Acceptance.Duration = 3

	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "8443"}}); err != nil {
		t.Fatalf("SaveStaged: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- fw.apply("test") }()

	// The moment the kernel is enforcing, the status must already say pending.
	//
	// Polled as fast as the scheduler allows, with no sleep between samples:
	// the gap this test is watching for — between nft.Apply returning and
	// acceptance.Start being called — is a handful of instructions, not
	// milliseconds. A 10ms poll interval missed it on roughly a third of runs
	// against the mutation that reintroduces the gap (moving Start below
	// nft.Apply); tightening the loop rather than the assertion is what the
	// brief for this task calls for.
	deadline := time.Now().Add(2 * time.Second)
	sawEnforcingWithoutAWindow := false
	for time.Now().Before(deadline) {
		s := fw.Status()
		if s.Active && s.Acceptance != shared.AcceptancePending {
			sawEnforcingWithoutAWindow = true
			break
		}
		if s.Acceptance == shared.AcceptancePending {
			if s.AcceptanceRemaining <= 0 || s.AcceptanceRemaining > 3 {
				t.Errorf("AcceptanceRemaining in a 3s window = %d, want 1..3", s.AcceptanceRemaining)
			}
			break
		}
		runtime.Gosched()
	}
	if sawEnforcingWithoutAWindow {
		t.Error("the kernel was enforcing while Status() reported no acceptance window; " +
			"unconfirmed rules were live and the interface showed nothing")
	}

	fw.acceptance.Cancel()
	if err := <-done; err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// An earlier review found that an operator rollback would write two
// apply_rolledback audit lines — one from apply's own !accepted branch,
// which unconditionally read the literal "timeout", and a second the fix
// added without removing the first. That could not be caught by a unit test:
// every unit-test Firewall holds an NftablesManager with a nil connection, so
// nft.Apply fails before apply ever reaches Wait(), and the whole
// Reason()-wiring this test exists for never runs. It also confirms the
// rollback actually reaches the kernel, not only the state files.
func TestIntegration_OperatorRollbackRestoresTheKernel(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	fw.cfg.Acceptance.Duration = 30

	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "8443"}}); err != nil {
		t.Fatalf("SaveStaged: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- fw.apply("test") }()

	waitForAcceptance(t, fw, shared.AcceptancePending)

	if !fw.Rollback() {
		t.Fatal("Rollback found no open window")
	}
	if err := <-done; err != nil {
		t.Fatalf("apply: %v", err)
	}

	// The port that was rolled back must not be in the kernel.
	if rs := ruleset(t); strings.Contains(rs, "8443") {
		t.Error("the rolled-back port is still in the kernel ruleset")
	}

	// The one assertion this task exists for: exactly one apply_rolledback
	// entry for this rollback, and its detail names the operator, not a
	// timeout that never happened.
	entries, err := readAuditLog(fw.cfg.AuditLogPath(), 200)
	if err != nil {
		t.Fatalf("readAuditLog: %v", err)
	}
	var rolledBack []shared.AuditLogEntry
	for _, e := range entries {
		if e.Action == "apply_rolledback" {
			rolledBack = append(rolledBack, e)
		}
	}
	if len(rolledBack) != 1 {
		t.Fatalf("got %d apply_rolledback entries, want exactly 1: %+v", len(rolledBack), rolledBack)
	}
	if rolledBack[0].Detail != "cancelled by operator" {
		t.Errorf("apply_rolledback detail = %q, want %q", rolledBack[0].Detail, "cancelled by operator")
	}
}

// A stop during the gap before the window opens — the rules read, the backup
// write, the nft snapshot subprocess, the promote, all of which run before
// acceptance.Start — must not hold shutdown either. CancelForShutdown's
// "stopping" latch exists exactly for this race: without it, a Stop that
// arrives before Start has run is silently discarded, the window then opens
// for its full length, and Stop sits behind Wait() until systemd's
// TimeoutStopSec kills the process with the unconfirmed rules still live.
//
// Unlike TestIntegration_StopDuringAnOpenWindowRollsBack, Stop is called
// immediately after dispatch rather than after waiting for the window to
// open — that gap before Start is exactly what this test is racing against.
func TestIntegration_StopDuringTheGapBeforeTheWindowOpens(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	fw.cfg.Acceptance.Duration = 3600 // long enough that only the shutdown latch can end it

	d := &Daemon{cfg: fw.cfg, firewall: fw, quit: make(chan struct{})}

	// Stage a change so a rollback has something visible to undo.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "4712"}}); err != nil {
		t.Fatalf("SaveStaged: %v", err)
	}

	resp := d.dispatch(shared.Command{Type: shared.CmdApplyRules})
	if !resp.Success {
		t.Fatalf("apply was not started: %s", resp.Error)
	}

	// No wait for the window here, deliberately: Stop must win the race
	// against apply even when it arrives before Start has run at all.
	stopped := make(chan struct{})
	go func() { d.Stop(); close(stopped) }()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop took more than 10s. It cancelled a window that had not opened yet, the " +
			"cancel was discarded, and it then waited out the full window — past systemd's " +
			"TimeoutStopSec, after which SIGKILL leaves the unconfirmed rules live")
	}

	// The effect, not the transient status: the unconfirmed rule must not
	// have survived, whether Stop won the race before Start or after.
	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	for _, r := range state.Current.TCP {
		if r.Port == "4712" {
			t.Error("the unconfirmed rule is still current; Stop did not roll it back")
		}
	}
}

// ---------------------------------------------------------------------------
// The first-apply rollback lockout
// ---------------------------------------------------------------------------

// The window's promise is "if you do not confirm, you get back to where you
// were". On a first apply, where you were is "not filtering" — and until 2.20
// this path enforced an empty rule set at policy drop instead, which closes SSH
// and the web interface with it. That is the opposite of the promise, on the
// one apply an operator has least reason to trust.
//
// Against a real kernel and not a mock on purpose: a mock would assert the call
// we chose to make, and the question is what the machine is left holding.
func TestIntegration_AnUnconfirmedFirstApplyLeavesTheHostUnfiltered(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 10 // the minimum; the test cancels rather than waits

	// A fresh installation is the whole premise: nothing applied, no marker.
	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if fw.everConfigured(state) {
		t.Fatal("the fixture is not a fresh installation, so this test proves nothing")
	}

	// The first apply this installation has ever made, and nobody confirms it.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22"}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		fw.acceptance.Cancel() // stands in for "nobody confirmed"
	}()
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// The assertion this whole task exists for. Enforcing() returns a plain
	// bool — there is no error to check.
	if fw.nft.Enforcing() {
		t.Fatalf("after an unconfirmed FIRST apply the machine is still filtering; "+
			"the table holds:\n%s", ruleset(t))
	}

	// And the record says so. The teardown succeeded here — against a real
	// kernel, which is the only place it can — so the honest entry is the
	// neutral one; TestRollback_FirstApplyTeardownFailureIsReportedHonestly
	// covers the other side, where it does not.
	var said bool
	for _, e := range auditEntries(t, fw.cfg) {
		if e.Action == "boot_enforce_failed" {
			t.Errorf("the teardown succeeded and this entry reports it as failed: %q", e.Detail)
		}
		if e.Action == "boot_not_configured" && strings.Contains(e.Detail, "not filtering") {
			said = true
		}
	}
	if !said {
		t.Errorf("the audit log does not record that this host was left unfiltered, which "+
			"is the entry an operator reads to find out what the rollback did; got %v",
			auditActions(t, fw.cfg))
	}
}

// The same thing again through the other door. The test above reaches rollback
// by cancelling the window; a window that simply expires is the other entrance
// to that code, and until this test nothing asserted it — which matters because
// the two paths differ in exactly the value that sits beside the entry the fix
// writes: AcceptanceReason is "cancelled by operator" on one and "timeout" on
// the other, and apply records it as the detail of apply_rolledback.
//
// No Cancel goroutine, therefore: the window is left to close on its own, which
// is what costs this test its ten seconds. The duration is the one its twin
// uses rather than a shorter value invented here, because "same fixture" is the
// point — a window this test alone made short would not be the window an
// operator gets.
//
// Raised by the wdk-ansible session, which automates exactly this apply.
func TestIntegration_AFirstApplyThatTimesOutLeavesTheHostUnfilteredToo(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 10 // waited out, not cancelled

	state, err := fw.rules.GetState()
	if err != nil {
		t.Fatal(err)
	}
	if fw.everConfigured(state) {
		t.Fatal("the fixture is not a fresh installation, so this test proves nothing")
	}

	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22"}}); err != nil {
		t.Fatal(err)
	}
	// Nothing confirms and nothing cancels. Apply blocks until the window closes.
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	if fw.nft.Enforcing() {
		t.Fatalf("after a first apply whose window timed out the machine is still "+
			"filtering; the table holds:\n%s", ruleset(t))
	}

	// The same audit claim as the cancel path — and the reason that tells the
	// two apart. apply_rolledback carries Acceptance.Reason() as its detail.
	var saidUnfiltered, saidTimeout bool
	for _, e := range auditEntries(t, fw.cfg) {
		if e.Action == "boot_enforce_failed" {
			t.Errorf("the teardown succeeded and this entry reports it as failed: %q", e.Detail)
		}
		if e.Action == "boot_not_configured" && strings.Contains(e.Detail, "not filtering") {
			saidUnfiltered = true
		}
		if e.Action == "apply_rolledback" {
			if e.Detail == "timeout" {
				saidTimeout = true
			} else {
				t.Errorf("apply_rolledback says %q; a window nobody touched ended on the "+
					"timeout, and recording an operator cancellation here would put a "+
					"person in the log who was never there", e.Detail)
			}
		}
	}
	if !saidUnfiltered {
		t.Errorf("the audit log does not record that this host was left unfiltered, which "+
			"is the entry an operator reads to find out what the rollback did; got %v",
			auditActions(t, fw.cfg))
	}
	if !saidTimeout {
		t.Errorf("no apply_rolledback entry with the timeout reason; got %v",
			auditActions(t, fw.cfg))
	}
}

// The other half, and it must keep working: a *second* apply that is not
// confirmed still restores the previous rules rather than tearing the table
// down. Without this, the fix above could be written as an unconditional Reset
// and stay green.
func TestIntegration_AnUnconfirmedLaterApplyStillRestoresThePreviousRules(t *testing.T) {
	fw := newTestFirewallWithRealNft(t)
	cfg := fw.cfg
	cfg.Acceptance.Enabled = true
	cfg.Acceptance.Duration = 10

	// One confirmed apply, so this installation is configured.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22"}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		fw.Accept()
	}()
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// A second apply that nobody confirms.
	if err := fw.rules.SaveStaged("tcp", []shared.PortRule{{Port: "22"}, {Port: "8443"}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for fw.acceptance.Status() != shared.AcceptancePending {
			time.Sleep(5 * time.Millisecond)
		}
		fw.acceptance.Cancel()
	}()
	if err := fw.Apply("test"); err != nil {
		t.Fatalf("second apply: %v", err)
	}

	if !fw.nft.Enforcing() {
		t.Fatal("a later rollback took the table down; it must restore the previous rules")
	}
	rs := ruleset(t)
	mustAcceptPort(t, "tcp dport 22", "the previous rule is enforced again")
	mustNotContain(t, rs, "tcp dport 8443", "the rolled-back rule must be gone")
}
