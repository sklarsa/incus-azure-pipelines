package provision

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var rfc5424Re = regexp.MustCompile(`^<14>1 (\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{6}Z) (\S+) azp-agent - - - (.*)$`)

func setupFakeAgentHome(t *testing.T, configScript, runScript string) (homeDir, scriptPath, logPath string) {
	t.Helper()

	homeDir = t.TempDir()
	scriptPath = filepath.Join(homeDir, "run_agent.sh")
	logPath = filepath.Join(homeDir, "azp-agent.log")

	require.NoError(t, os.WriteFile(scriptPath, []byte(runAgentScript), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".token"), []byte("dummy-token"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "config.sh"), []byte("#!/bin/bash\n"+configScript+"\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "run.sh"), []byte("#!/bin/bash\n"+runScript+"\n"), 0o755))
	return homeDir, scriptPath, logPath
}

func runAgentCmd(ctx context.Context, homeDir, scriptPath, logPath, syslogAddr string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, scriptPath, "--agent", "test-0", "--pool", "test-pool", "--url", "https://dev.azure.com/example")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"AGENT_HOME=" + homeDir,
		"LOG_FILE=" + logPath,
		"AGENT_SKIP_POWEROFF=1",
	}
	if syslogAddr != "" {
		env = append(env, "AGENT_LOG_SYSLOG_ADDR="+syslogAddr)
	}
	cmd.Env = env
	return cmd
}

func allocateUnusedUDPAddr(t *testing.T, network, addr string) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket(network, addr)
	require.NoError(t, err)
	udpAddr := pc.LocalAddr().(*net.UDPAddr)
	require.NoError(t, pc.Close())
	return udpAddr
}

func TestRunAgent_NoUDPListener_DoesNotStallAndWritesLog(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	unusedAddr := allocateUnusedUDPAddr(t, "udp4", "127.0.0.1:0")
	homeDir, scriptPath, logPath := setupFakeAgentHome(t,
		`echo "config args: $*"`,
		`
for i in $(seq 1 200); do
  echo "stdout line $i"
done
echo "stderr error line" >&2
echo ""
printf 'crlf line\r\n'
printf 'non-utf8 \xff\xfe bytes\n'
python3 -c 'print("L" * 12000)'
echo "env_leaked=${AGENT_LOG_SYSLOG_ADDR:-unset}"
`,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := runAgentCmd(ctx, homeDir, scriptPath, logPath, unusedAddr.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "run_agent.sh failed: %s", string(out))

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(data)

	assert.Contains(t, content, "config args: --unattended")
	assert.Contains(t, content, "stdout line 1\n")
	assert.Contains(t, content, "stdout line 200\n")
	assert.Contains(t, content, "stderr error line\n")
	assert.Contains(t, content, strings.Repeat("L", 12000)+"\n")
	assert.Contains(t, content, "env_leaked=unset\n")
}

func TestRunAgent_SyslogListenerStartStopRestartMidJob(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	udpAddr := allocateUnusedUDPAddr(t, "udp4", "127.0.0.1:0")
	homeDir, scriptPath, logPath := setupFakeAgentHome(t,
		`echo "config-ok"`,
		`
wait_file() {
  local f="$1"
  for _ in $(seq 1 200); do
    [[ -f "$f" ]] && return 0
    sleep 0.05
  done
  echo "timed out waiting for $f" >&2
  exit 1
}

echo "phase1-no-listener-a"
echo "phase1-no-listener-b"
touch "$HOME/phase1.done"

wait_file "$HOME/phase2.go"
echo "phase2-with-listener-a"
echo "phase2-with-listener-b" >&2
touch "$HOME/phase2.done"

wait_file "$HOME/phase3.go"
echo "phase3-listener-down-a"
echo "phase3-listener-down-b"
touch "$HOME/phase3.done"

wait_file "$HOME/phase4.go"
echo "phase4-listener-back-a"
echo "phase4-listener-back-b"
`,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := runAgentCmd(ctx, homeDir, scriptPath, logPath, udpAddr.String())
	require.NoError(t, cmd.Start())

	waitForFile := func(name string) {
		t.Helper()
		path := filepath.Join(homeDir, name)
		require.Eventually(t, func() bool {
			_, err := os.Stat(path)
			return err == nil
		}, 10*time.Second, 25*time.Millisecond, "timed out waiting for %s", name)
	}

	// Phase 1 completes with nothing listening on udpAddr.
	waitForFile("phase1.done")

	// Start UDP listener before phase 2.
	conn, err := net.ListenUDP("udp4", udpAddr)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "phase2.go"), nil, 0o644))

	waitForFile("phase2.done")
	phase2Packets := readUDPPackets(t, conn, []string{"phase2-with-listener-a", "phase2-with-listener-b"})
	require.NoError(t, conn.Close())

	// Phase 3 runs while listener is stopped (simulating collector restart).
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "phase3.go"), nil, 0o644))
	waitForFile("phase3.done")

	// Re-bind UDP listener on the exact same port before phase 4.
	conn2, err := net.ListenUDP("udp4", udpAddr)
	require.NoError(t, err)
	defer func() { _ = conn2.Close() }()
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "phase4.go"), nil, 0o644))

	phase4Packets := readUDPPackets(t, conn2, []string{"phase4-listener-back-a", "phase4-listener-back-b"})
	require.NoError(t, cmd.Wait())

	expectedHost, err := os.Hostname()
	require.NoError(t, err)
	for _, pkt := range append(phase2Packets, phase4Packets...) {
		m := rfc5424Re.FindStringSubmatch(pkt)
		require.NotNil(t, m, "packet is not valid RFC 5424 syslog: %q", pkt)
		_, parseErr := time.Parse("2006-01-02T15:04:05.000000Z", m[1])
		require.NoError(t, parseErr, "invalid RFC 5424 timestamp in %q", pkt)
		assert.Equal(t, expectedHost, m[2])
	}

	// Verify azp-agent.log contains every phase regardless of listener state.
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(data)
	for _, want := range []string{
		"phase1-no-listener-a",
		"phase1-no-listener-b",
		"phase2-with-listener-a",
		"phase2-with-listener-b",
		"phase3-listener-down-a",
		"phase3-listener-down-b",
		"phase4-listener-back-a",
		"phase4-listener-back-b",
	} {
		assert.Contains(t, content, want)
	}
}

func readUDPPackets(t *testing.T, conn *net.UDPConn, wantSubstrings []string) []string {
	t.Helper()
	var got []string
	found := make(map[string]bool, len(wantSubstrings))
	buf := make([]byte, 65535)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(found) < len(wantSubstrings) {
		require.NoError(t, conn.SetReadDeadline(deadline))
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		pkt := string(buf[:n])
		got = append(got, pkt)
		for _, sub := range wantSubstrings {
			if strings.Contains(pkt, sub) {
				found[sub] = true
			}
		}
	}
	for _, sub := range wantSubstrings {
		assert.True(t, found[sub], "missing expected syslog packet containing %q (received: %v)", sub, got)
	}
	return got
}

func TestRunAgent_UnconfiguredSyslog_WritesLogUnchanged(t *testing.T) {
	homeDir, scriptPath, logPath := setupFakeAgentHome(t,
		`echo "configured"`,
		`echo "job ran cleanly"`,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := runAgentCmd(ctx, homeDir, scriptPath, logPath, "")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "run_agent.sh failed: %s", string(out))

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "configured\n")
	assert.Contains(t, string(data), "job ran cleanly\n")
}

func TestRunAgent_MalformedSyslogAddr_DoesNotStallAndWritesLog(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	homeDir, scriptPath, logPath := setupFakeAgentHome(t,
		`echo "configured"`,
		`echo "still wrote log"`,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := runAgentCmd(ctx, homeDir, scriptPath, logPath, "not-valid-addr")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "run_agent.sh failed: %s", string(out))

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "still wrote log\n")
}
