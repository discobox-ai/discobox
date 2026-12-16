package sshd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// directTCPIPMsg is RFC 4254 §7.2's direct-tcpip channel-open payload.
type directTCPIPMsg struct {
	HostToConnect     string
	PortToConnect     uint32
	OriginatorAddress string
	OriginatorPort    uint32
}

// handleDirectTCPIPChannel serves an SSH direct-tcpip channel (ssh -L / -D)
// by dialing host:port from inside the target sandbox's network namespace
// (ADR 0024 §3), through the new sandbox-agent /tcp/attach endpoint reached
// via the same lease chain and pool-agent target as exec attaches.
func (s *Server) handleDirectTCPIPChannel(ctx context.Context, newChannel ssh.NewChannel, projectID, sandboxID string) {
	var payload directTCPIPMsg
	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "malformed direct-tcpip request")
		return
	}

	s.forwardStream(ctx, newChannel, projectID, sandboxID, poolagentauth.ScopeTCPConnect, "/tcp/attach", url.Values{
		"host": {payload.HostToConnect},
		"port": {strconv.FormatUint(uint64(payload.PortToConnect), 10)},
	})
}

func (s *Server) handleDirectStreamLocalChannel(ctx context.Context, newChannel ssh.NewChannel, projectID, sandboxID string) {
	// OpenSSH sends the socket path followed by a reserved string and uint32.
	var payload struct {
		Path         string
		Reserved     string
		ReservedPort uint32
	}
	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "malformed direct-streamlocal request")
		return
	}
	s.forwardStream(ctx, newChannel, projectID, sandboxID, poolagentauth.ScopeUnixConnect, "/unix/attach", url.Values{"path": {payload.Path}})
}

func (s *Server) forwardStream(ctx context.Context, newChannel ssh.NewChannel, projectID, sandboxID, scope, endpoint string, query url.Values) {
	lease, sandboxModel, err := s.sandboxes.AcquireSandboxHTTPClient(ctx, projectID, sandboxID, []string{scope}, services.SandboxAction("ssh port forward"))
	if err != nil {
		s.logger.Warn("ssh stream authorization failed", "project", projectID, "sandbox", sandboxID, "channel", newChannel.ChannelType(), "error", err)
		_ = newChannel.Reject(ssh.ConnectionFailed, noticeText(err.Error()))
		return
	}
	defer lease.Release()

	attachURL, err := sandboxagentclient.TargetURL(lease.BaseURL, sandboxModel.ProjectID, sandboxModel.PoolID, sandboxModel.ID, endpoint)
	if err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, noticeText(err.Error()))
		return
	}
	attachURL.RawQuery = query.Encode()
	conn, err := dialFrameWebSocket(ctx, sandboxagentclient.HTTPClient(lease), attachURL, newChannel.ChannelType()+" attach")
	if err != nil {
		s.logger.Warn("ssh stream dial failed", "project", projectID, "sandbox", sandboxID, "channel", newChannel.ChannelType(), "error", err)
		// Reject before accepting so the client gets a channel-open failure.
		_ = newChannel.Reject(ssh.ConnectionFailed, noticeText(err.Error()))
		return
	}
	defer conn.Close()

	channel, requests, err := newChannel.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	go func() {
		// The request stream closes on a full channel close, including when
		// the client goes away. EOF alone only closes the input half.
		ssh.DiscardRequests(requests)
		_ = conn.Close()
	}()

	pumpForwardedStream(channel, conn, s.logger)
}

// pumpForwardedStream bridges the SSH channel and the tunnel's attach connection
// until both sides are done. A forwarded stream has no exit code,
// so unlike the session-channel pump there is no Exit frame to wait for.
//
// Each direction ends on its own, because a forwarded connection's two halves
// do. The client saying it is done sending becomes CloseInput; the target
// saying so arrives as CloseOutput and becomes the SSH channel's EOF, leaving
// the other half open (ADR 0024 §4). Only the attach connection ending closes
// the channel, and it has to: once it is gone nothing can be delivered either
// way, and closing is also what unblocks the reader below.
func pumpForwardedStream(channel ssh.Channel, conn execstream.Conn, logger *slog.Logger) {

	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := channel.Read(buf)
			if n > 0 {
				if werr := conn.WriteFrame(frame.Input, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = conn.WriteFrame(frame.CloseInput, nil)
				}
				return
			}
		}
	}()

readLoop:
	for {
		f, err := conn.ReadFrame()
		if err != nil {
			break readLoop
		}
		switch f.Type {
		case frame.Stdout:
			if _, err := channel.Write(f.Payload); err != nil {
				break readLoop
			}
		case frame.CloseOutput:
			// The target is done sending and may still be receiving: EOF on
			// this half of the channel, and the other half stays open.
			_ = channel.CloseWrite()
		case frame.Error:
			// Not the client's to see — an SSH channel carries no error for a
			// forwarded connection — but a tunnel that failed inside the
			// sandbox must not look like one that simply ended.
			logger.Warn("ssh stream tunnel failed", "error", strings.TrimSpace(string(f.Payload)))
		}
	}
}
