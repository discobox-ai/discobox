package sandboxruntime

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/moby/moby/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A power operation's error is stalled only when it says the pool lost sight
// of the operation, and a refusal, the agent's own wait and a known exit stay
// failed whatever else they carry (ADR 26-12-12-853 §1). An error nothing
// classifies stays failed.
func TestPowerOutcomeClassifiesAtTheSource(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		stalled bool
	}{
		"a step its window cut":         {&placeStepCut{"apply wrote nothing for 5m0s"}, true},
		"a fixed window that ran out":   {fmt.Errorf("wait for systemd: %w", context.DeadlineExceeded), true},
		"a provider that timed out":     {fmt.Errorf("archil: GET /api/sandboxes: %w", &net.OpError{Op: "read", Err: errors.New("i/o timeout")}), true},
		"a provider's 503":              {fmt.Errorf("archil: %w", machine.ErrUnavailable), true},
		"a guest not reachable":         {fmt.Errorf("exec: %w", machine.ErrUnreachable), true},
		"a name already taken":          {fmt.Errorf("create: %w", machine.ErrExists), true},
		"boxd's gRPC unavailable":       {status.Error(codes.Unavailable, "connection refused"), true},
		"boxd's gRPC deadline":          {status.Error(codes.DeadlineExceeded, "deadline"), true},
		"a stop its driver failed":      {outcomeUnknown(errors.New("the guest refused to power off")), true},
		"the agent's wait":              {errors.Join(errAgentNeverUp, context.DeadlineExceeded), false},
		"a guest init recorded lost":    {&guestInitLostError{err: fmt.Errorf("init: %w", machine.ErrUnreachable)}, false},
		"no container":                  {ErrNoContainer, false},
		"an image the pool cannot have": {fmt.Errorf("%w: gone", ErrImageUnavailable), false},
		"a driver that refuses":         {fmt.Errorf("pause: %w", machine.ErrUnsupported), false},
		"a known exit":                  {errors.New("systemctl stop: exit 1: unit failed"), false},
		"boxd's gRPC refusal":           {status.Error(codes.InvalidArgument, "bad snapshot"), false},
		"nothing classified":            {errors.New("something new"), false},
		"a sandbox agent that reset":    {fmt.Errorf("deliver runtime config: %w", &url.Error{Op: "Post", URL: "http://agent/config", Err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}}), true},
		"a connection closed under it":  {&url.Error{Op: "Get", URL: "https://archil/api", Err: io.EOF}, true},
		"a certificate not trusted":     {fmt.Errorf("archil: %w", &url.Error{Op: "Get", URL: "https://archil/api", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}), false},
		"a URL that does not parse":     {&url.Error{Op: "parse", URL: "::archil", Err: errors.New("missing protocol scheme")}, false},
		"a name that does not resolve":  {&url.Error{Op: "Get", URL: "https://archil/api", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "archil", IsNotFound: true}}}, false},
		"a body that ended early":       {fmt.Errorf("decode the answer: %w", io.ErrUnexpectedEOF), false},
	} {
		t.Run(name, func(t *testing.T) {
			got := PowerOutcome(tc.err)
			if errors.Is(got, ErrStalled) != tc.stalled {
				t.Fatalf("PowerOutcome(%v) stalled = %t, want %t", tc.err, !tc.stalled, tc.stalled)
			}
			if got.Error() != tc.err.Error() {
				t.Fatalf("PowerOutcome changed the message to %q", got.Error())
			}
			if !errors.Is(got, tc.err) {
				t.Fatal("PowerOutcome dropped the error it classified")
			}
		})
	}
	if PowerOutcome(nil) != nil {
		t.Fatal("PowerOutcome(nil) is not nil")
	}
}

// A machine whose stop its driver failed, and which then reads running, may
// still go down: its stop is stalled, not failed (ADR 26-12-12-853 §1).
func TestAMachineStopItsDriverFailedIsStalled(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	if _, err := f.runtime.CreateSandbox(ctx, machineCreate("sbx_1"), false); err != nil {
		t.Fatal(err)
	}
	f.driver.shutdownRefused.Store(true)
	f.driver.killRefused.Store(true)
	err := f.runtime.StopSandbox(ctx, "sbx_1", nil)
	if err == nil {
		t.Fatal("StopSandbox = nil, want the driver's failure")
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("PowerOutcome(%v) is not stalled", err)
	}
}

// Only a driver whose read of stopped proves a machine off confirms a stop
// its driver failed by that read, and a driver nobody has shown to be one is
// not (ADR 26-12-12-853 §1).
func TestOnlyADriverWhoseReadProvesItConfirmsAFailedStop(t *testing.T) {
	for driver, want := range map[string]bool{"archil": false, "boxd": false, "hcs": false, "daytona": false, "a-served-name": false, "libkrun": true, "vz": true, "docker": true, "fake": true} {
		if got := stoppedReadProves(driver); got != want {
			t.Errorf("stoppedReadProves(%q) = %v, want %v", driver, got, want)
		}
	}
}

// The stop inside a create's restart onto what was placed is classified as
// stopMachine's is: one its driver failed, and which does not read stopped,
// is stalled, not failed (ADR 26-12-12-853 §1; #2441).
func TestARestartOntoAPlacementWhoseStopFailedIsStalled(t *testing.T) {
	f := newMachineFixture(t, nil)
	f.driver.cannotMountInPlace = true
	f.driver.shutdownRefused.Store(true)
	f.driver.killRefused.Store(true)
	_, err := f.runtime.CreateSandbox(context.Background(), machineCreate("sbx_9"), false)
	if err == nil || !strings.Contains(err.Error(), "restart sandbox sbx_9's machine") {
		t.Fatalf("CreateSandbox = %v, want the restart's stop failure", err)
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("PowerOutcome(%v) is not stalled", err)
	}
}

// A Docker daemon the pool cannot reach is a provider that did not answer:
// the moby client's own error for a refused connection is stalled, though it
// carries no net.Error, so DriverUnanswered alone would leave it failed
// (ADR 26-12-12-853 §1).
func TestADockerDaemonThatDoesNotAnswerIsStalled(t *testing.T) {
	// A socket path is bounded (104 bytes on darwin, 108 on Linux), which a
	// CI runner's temporary directory can pass: a short directory is made
	// instead, under /tmp, or Windows's own temporary directory, which has
	// no /tmp.
	path := filepath.Join(t.TempDir(), "docker.sock")
	if len(path) >= 100 {
		root := "/tmp"
		if runtime.GOOS == "windows" {
			root = ""
		}
		short, err := os.MkdirTemp(root, "dsock")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(short) })
		path = filepath.Join(short, "docker.sock")
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	// The socket stays, and nothing listens on it: a daemon gone away, whose
	// connection is refused.
	l.SetUnlinkOnClose(false)
	l.Close()
	docker, err := client.New(client.WithHost("unix://" + path))
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	_, err = docker.ContainerStop(context.Background(), "sbx-1", client.ContainerStopOptions{})
	if err == nil {
		t.Fatal("a stop through a socket nothing listens on succeeded")
	}
	if DriverUnanswered(err) {
		t.Fatalf("DriverUnanswered(%v): the moby client kept the transport's error, so this tests nothing of its own", err)
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("PowerOutcome(%v) is not stalled", err)
	}
}
