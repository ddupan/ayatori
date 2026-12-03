//go:build integration

package dnsplugin_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/dnsplugin"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	zoneName = "lb.example.test"
	name     = "web.team." + zoneName
	// role 让测试二进制扮演子进程或主进程：子进程不继承环境变量，由命令显式给出。
	role = "AYATORI_DNSPLUGIN_TEST_ROLE"
	// backendURL 是 parent 角色连接的 PowerDNS 地址。
	backendURL = "AYATORI_DNSPLUGIN_TEST_URL"
)

func TestMain(m *testing.M) {
	switch os.Getenv(role) {
	case "child":
		dnsplugin.Serve()
		os.Exit(0)
	case "parent":
		runParent()
	}
	os.Exit(m.Run())
}

// runParent 启动子进程并调用一次，然后报告就绪并等待被杀。
func runParent() {
	client := newClient(os.Getenv(backendURL), time.Second)
	_, _ = client.Record(context.Background(), name)
	fmt.Println("ready")
	select {}
}

func childCommand() *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = []string{role + "=child"}
	return cmd
}

func newClient(url string, timeout time.Duration) *dnsplugin.Client {
	return dnsplugin.New(dnsplugin.Config{
		Command: childCommand,
		URL:     url,
		APIKey:  testenv.PowerDNSAPIKey,
		Zone:    zoneName,
		Timeout: timeout,
		Logger:  slog.New(slog.DiscardHandler),
	})
}

func start(t *testing.T, url string, timeout time.Duration) *dnsplugin.Client {
	t.Helper()
	client := newClient(url, timeout)
	t.Cleanup(client.Close)
	return client
}

// children 从 /proc 找出 parent 的子进程。
func children(t *testing.T, parent int) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// comm 可能含空格与括号，取最后一个 ')' 之后的字段：state ppid ...
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 1 && fields[1] == strconv.Itoa(parent) && fields[0] != "Z" {
			pids = append(pids, pid)
		}
	}
	return pids
}

func onlyChild(t *testing.T) int {
	t.Helper()
	pids := children(t, os.Getpid())
	if len(pids) != 1 {
		t.Fatalf("want exactly one child process, got %v", pids)
	}
	return pids[0]
}

func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !condition(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// stuckBackend 接受连接但从不应答：真实的卡住，而非模拟的错误。
func stuckBackend(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var conns []net.Conn
		defer func() {
			for _, conn := range conns {
				_ = conn.Close()
			}
		}()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return "http://" + listener.Addr().String()
}

func TestContractThroughChildProcess(t *testing.T) {
	client := start(t, testenv.PowerDNSZone(t, zoneName), 10*time.Second)
	ctx := t.Context()
	vip := netip.MustParseAddr("10.62.0.10")

	if record, err := client.Record(ctx, name); err != nil || len(record) != 0 {
		t.Fatalf("before publishing: %v %v", record, err)
	}
	if err := client.Publish(ctx, name, vip); err != nil {
		t.Fatal("publish:", err)
	}
	if record, err := client.Record(ctx, name); err != nil || !slices.Equal(record, []netip.Addr{vip}) {
		t.Fatalf("after publishing: %v %v", record, err)
	}
	for range 2 {
		if err := client.Remove(ctx, name); err != nil {
			t.Fatal("remove:", err)
		}
	}
	if record, err := client.Record(ctx, name); err != nil || len(record) != 0 {
		t.Fatalf("after removing: %v %v", record, err)
	}
}

func TestCredentialsReachChildOnlyOverTheSocket(t *testing.T) {
	// 主进程环境中的秘密若被子进程继承，就会出现在它的 environ 中。
	t.Setenv("AYATORI_DNSPLUGIN_TEST_SECRET", testenv.PowerDNSAPIKey)
	client := start(t, testenv.PowerDNSZone(t, zoneName), 10*time.Second)
	if _, err := client.Record(t.Context(), name); err != nil {
		t.Fatal("record:", err)
	}
	pid := onlyChild(t)
	for _, file := range []string{"environ", "cmdline"} {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", pid, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), testenv.PowerDNSAPIKey) {
			t.Fatalf("API key is visible in the child's %s", file)
		}
	}
}

func TestCrashedChildIsReplaced(t *testing.T) {
	client := start(t, testenv.PowerDNSZone(t, zoneName), 10*time.Second)
	if _, err := client.Record(t.Context(), name); err != nil {
		t.Fatal("record:", err)
	}
	crashed := onlyChild(t)
	if err := syscall.Kill(crashed, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a replacement child answers", func() bool {
		_, err := client.Record(t.Context(), name)
		return err == nil
	})
	if replacement := onlyChild(t); replacement == crashed {
		t.Fatal("the crashed child is still in use")
	}
}

func TestStuckCallIsAbandonedAndChildReplaced(t *testing.T) {
	client := start(t, stuckBackend(t), 300*time.Millisecond)
	began := time.Now()
	_, err := client.Record(t.Context(), name)
	if err == nil {
		t.Fatal("a call to a stuck backend succeeded")
	}
	// 超时之后杀掉子进程：优雅退出最多再等 2s。
	if elapsed := time.Since(began); elapsed > 5*time.Second {
		t.Fatalf("stuck call took %s", elapsed)
	}
	if pids := children(t, os.Getpid()); len(pids) != 0 {
		t.Fatalf("stuck child %v is still running", pids)
	}
	if _, err := client.Record(t.Context(), name); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want another timeout from a fresh child", err)
	}
}

func TestChildDiesWithParent(t *testing.T) {
	parent := exec.Command(os.Args[0], "-test.run=^$")
	parent.Env = append(os.Environ(), role+"=parent", backendURL+"=http://127.0.0.1:1")
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Process.Kill(); _ = parent.Wait() })
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("parent did not get ready: %q %v", line, err)
	}
	pids := children(t, parent.Process.Pid)
	if len(pids) != 1 {
		t.Fatalf("want exactly one child of the parent, got %v", pids)
	}

	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the child exits with its parent", func() bool { return !alive(pids[0]) })
}
