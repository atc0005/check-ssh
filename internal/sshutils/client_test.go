// Copyright 2023 Adam Chalkley
//
// https://github.com/atc0005/check-ssh
//
// Licensed under the MIT License. See LICENSE file in the project root for
// full license information.

package sshutils

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/crypto/ssh"
)

const (
	testSSHUser      = "user"
	testSSHPassword  = "correct"
	testExecOKOutput = "ok\n"
)

func startTCPStub(t *testing.T, handler func(net.Conn)) (string, int) {
	t.Helper()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go handler(conn)
		}
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("failed to split host/port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("failed to parse port: %v", err)
	}

	return host, port
}

func testSSHServerConfig(t *testing.T, username, password string) *ssh.ServerConfig {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("failed to create ssh signer: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if conn.User() == username && string(pass) == password {
				return nil, nil
			}
			return nil, errors.New("invalid credentials")
		},
	}
	cfg.AddHostKey(signer)

	return cfg
}

func startExecSSHServer(t *testing.T, execHandler func(ssh.Channel)) (string, int) {
	t.Helper()

	serverCfg := testSSHServerConfig(t, testSSHUser, testSSHPassword)
	return startTCPStub(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		sshConn, chans, reqs, err := ssh.NewServerConn(conn, serverCfg)
		if err != nil {
			return
		}
		defer func() { _ = sshConn.Close() }()
		go ssh.DiscardRequests(reqs)
		for newChan := range chans {
			if newChan.ChannelType() != "session" {
				_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel type")
				continue
			}
			ch, chReqs, err := newChan.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = ch.Close() }()
				for req := range chReqs {
					if req.Type == "exec" {
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
						execHandler(ch)
						return
					}
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
				}
			}()
		}
	})
}

func assertLoginTimesOut(t *testing.T, ctx context.Context, host string, port int, timeout time.Duration) {
	t.Helper()

	cfg := SSHPasswordAuthConfig{
		Server:      host,
		Port:        port,
		Username:    testSSHUser,
		Password:    "pass",
		NetworkType: NetTypeTCP4,
		Timeout:     timeout,
	}

	start := time.Now()
	client, session, err := LoginWithPasswordAuth(ctx, cfg, zerolog.Nop())
	elapsed := time.Since(start)

	if session != nil {
		_ = session.Close()
	}
	if client != nil {
		_ = client.Close()
	}

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !errors.Is(err, ErrNetworkConnectionFailed) {
		t.Errorf("expected ErrNetworkConnectionFailed, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("expected login to abort near %v, took %v", timeout, elapsed)
	}
}

func TestLoginWithPasswordAuthHandshakeTimeout(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	host, port := startTCPStub(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		<-done
	})

	timeout := 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	assertLoginTimesOut(t, ctx, host, port, timeout)
}

func TestLoginWithPasswordAuthConfigTimeoutWithoutContextDeadline(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	host, port := startTCPStub(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		// Send an SSH banner, then stall during key exchange.
		_, _ = conn.Write([]byte("SSH-2.0-StallTest\r\n"))
		<-done
	})

	assertLoginTimesOut(t, context.Background(), host, port, 200*time.Millisecond)
}

func TestLoginWithPasswordAuthAuthFailureStillClassified(t *testing.T) {
	t.Parallel()

	serverCfg := testSSHServerConfig(t, testSSHUser, testSSHPassword)
	host, port := startTCPStub(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if sshConn, _, _, err := ssh.NewServerConn(conn, serverCfg); err == nil {
			_ = sshConn.Close()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cfg := SSHPasswordAuthConfig{
		Server:      host,
		Port:        port,
		Username:    testSSHUser,
		Password:    "wrong",
		NetworkType: NetTypeTCP4,
		Timeout:     2 * time.Second,
	}

	client, session, err := LoginWithPasswordAuth(ctx, cfg, zerolog.Nop())
	if session != nil {
		_ = session.Close()
	}
	if client != nil {
		_ = client.Close()
	}

	if err == nil {
		t.Fatal("expected authentication error, got nil")
	}
	if !errors.Is(err, ErrAuthenticationFailed) {
		t.Errorf("expected ErrAuthenticationFailed, got: %v", err)
	}
}

func TestLoginWithPasswordAuthSuccessRespectsCallerContextDeadline(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	host, port := startExecSSHServer(t, func(_ ssh.Channel) {
		select {
		case <-time.After(2 * time.Second):
		case <-done:
		}
	})

	timeout := 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cfg := SSHPasswordAuthConfig{
		Server:      host,
		Port:        port,
		Username:    testSSHUser,
		Password:    testSSHPassword,
		NetworkType: NetTypeTCP4,
		Timeout:     timeout,
	}

	client, session, err := LoginWithPasswordAuth(ctx, cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("expected successful login, got: %v", err)
	}
	defer func() { _ = client.Close() }()
	defer func() { _ = session.Close() }()

	start := time.Now()
	_, err = session.CombinedOutput("sleep 10")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error during command execution, got nil")
	}
	if elapsed > 1500*time.Millisecond {
		t.Errorf("expected command to abort near %v, took %v", timeout, elapsed)
	}
}

func TestLoginWithPasswordAuthConfigTimeoutClearedAfterLogin(t *testing.T) {
	t.Parallel()

	host, port := startExecSSHServer(t, func(ch ssh.Channel) {
		time.Sleep(250 * time.Millisecond)
		_, _ = ch.Write([]byte(testExecOKOutput))
		_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
	})

	cfg := SSHPasswordAuthConfig{
		Server:      host,
		Port:        port,
		Username:    testSSHUser,
		Password:    testSSHPassword,
		NetworkType: NetTypeTCP4,
		Timeout:     150 * time.Millisecond,
	}

	client, session, err := LoginWithPasswordAuth(context.Background(), cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("expected successful login, got: %v", err)
	}
	defer func() { _ = client.Close() }()
	defer func() { _ = session.Close() }()

	out, err := session.CombinedOutput("echo ok")
	if err != nil {
		t.Fatalf("expected command after login to succeed when caller context has no deadline, got: %v", err)
	}
	if string(out) != testExecOKOutput {
		t.Errorf("unexpected output: want %q, got %q", testExecOKOutput, string(out))
	}
}

func TestLoginWithPasswordAuthRestoresLongerCallerContextDeadline(t *testing.T) {
	t.Parallel()

	host, port := startExecSSHServer(t, func(ch ssh.Channel) {
		time.Sleep(250 * time.Millisecond)
		_, _ = ch.Write([]byte(testExecOKOutput))
		_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cfg := SSHPasswordAuthConfig{
		Server:      host,
		Port:        port,
		Username:    testSSHUser,
		Password:    testSSHPassword,
		NetworkType: NetTypeTCP4,
		Timeout:     150 * time.Millisecond,
	}

	client, session, err := LoginWithPasswordAuth(ctx, cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("expected successful login, got: %v", err)
	}
	defer func() { _ = client.Close() }()
	defer func() { _ = session.Close() }()

	out, err := session.CombinedOutput("echo ok")
	if err != nil {
		t.Fatalf("expected command to succeed under longer caller deadline, got: %v", err)
	}
	if string(out) != testExecOKOutput {
		t.Errorf("unexpected output: want %q, got %q", testExecOKOutput, string(out))
	}
}
