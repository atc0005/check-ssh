// Copyright 2023 Adam Chalkley
//
// https://github.com/atc0005/check-ssh
//
// Licensed under the MIT License. See LICENSE file in the project root for
// full license information.

package sshutils

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/crypto/ssh"
)

func isTimeoutErr(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// newClient opens a connection to the specified SSH server using the
// specified authentication details, network type. A connected client and its
// underlying network connection are returned or an error if one occurs.
func newClient(ctx context.Context, sshPasswordAuthConfig SSHPasswordAuthConfig, sshConfig *ssh.ClientConfig, logger zerolog.Logger) (*ssh.Client, net.Conn, error) {
	logger = logger.With().
		Str("hostname", sshPasswordAuthConfig.Server).
		Str("net_type", sshPasswordAuthConfig.NetworkType).
		Logger()

	logger.Debug().Msg("resolving hostname")

	addrs, err := resolveIPAddresses(ctx, sshPasswordAuthConfig, logger)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"resolve hostname %s to %s IPs: %w",
			sshPasswordAuthConfig.Server,
			networkTypeToIPTypeStr(sshPasswordAuthConfig.NetworkType),
			err,
		)
	}

	conn, connectErr := openConnection(
		ctx,
		addrs,
		sshPasswordAuthConfig.Port,
		sshPasswordAuthConfig.NetworkType,
		logger,
	)

	if connectErr != nil {
		return nil, nil, fmt.Errorf(
			"failed to create client connection to %s (port %d): %w",
			sshPasswordAuthConfig.Server,
			sshPasswordAuthConfig.Port,
			connectErr,
		)
	}

	// ssh.NewClientConn does not honor ssh.ClientConfig.Timeout (which only
	// applies to ssh.Dial), so enforce the context deadline on the underlying
	// connection to prevent SSH handshake/auth stalls from hanging.
	if deadline, ok := ctx.Deadline(); ok {
		if deadlineErr := conn.SetDeadline(deadline); deadlineErr != nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf(
				"failed to apply deadline to connection for %s (port %d): %v: %w",
				sshPasswordAuthConfig.Server,
				sshPasswordAuthConfig.Port,
				deadlineErr,
				ErrNetworkConnectionFailed,
			)
		}
	}

	sshConn, sshNewChan, sshRequestChan, clientConnErr := ssh.NewClientConn(
		conn,
		conn.RemoteAddr().String(),
		sshConfig,
	)

	if clientConnErr != nil {
		_ = conn.Close()

		sentinel := ErrAuthenticationFailed
		msgPrefix := "failed to establish authenticated SSH session"
		if isTimeoutErr(ctx, clientConnErr) {
			sentinel = ErrNetworkConnectionFailed
			msgPrefix = "timed out establishing SSH session"
		}

		ip, port, splitErr := net.SplitHostPort(conn.RemoteAddr().String())
		if splitErr == nil {
			return nil, nil, fmt.Errorf(
				"%s to %s (ip: %s, port: %s): %s: %w",
				msgPrefix,
				sshPasswordAuthConfig.Server,
				ip,
				port,
				clientConnErr,
				sentinel,
			)
		}

		return nil, nil, fmt.Errorf(
			"%s to %s using IP:Port %s: %s: %w",
			msgPrefix,
			sshPasswordAuthConfig.Server,
			conn.RemoteAddr().String(),
			clientConnErr,
			sentinel,
		)
	}

	client := ssh.NewClient(sshConn, sshNewChan, sshRequestChan)

	return client, conn, nil
}

// LoginWithPasswordAuth attempts to use the given credentials and SSH
// server host value to perform password authentication. If successful,
// pointers to a SSH client and session are returned, otherwise an error is
// returned.
func LoginWithPasswordAuth(
	ctx context.Context,
	sshPasswordAuthConfig SSHPasswordAuthConfig,
	logger zerolog.Logger,
) (*ssh.Client, *ssh.Session, error) {
	switch {
	case strings.TrimSpace(sshPasswordAuthConfig.Username) == "":
		return nil, nil, fmt.Errorf(
			"%w: required username not provided",
			ErrMissingValue,
		)
	case strings.TrimSpace(sshPasswordAuthConfig.Server) == "":
		return nil, nil, fmt.Errorf(
			"%w: required host not provided",
			ErrMissingValue,
		)
	case strings.TrimSpace(sshPasswordAuthConfig.Password) == "":
		return nil, nil, fmt.Errorf(
			"%w: required password not provided",
			ErrMissingValue,
		)
	}

	callerDeadline, callerHasDeadline := ctx.Deadline()
	loginCtx := ctx
	if sshPasswordAuthConfig.Timeout > 0 {
		var cancel context.CancelFunc
		loginCtx, cancel = context.WithTimeout(ctx, sshPasswordAuthConfig.Timeout)
		defer cancel()
	}

	sshConfig := &ssh.ClientConfig{
		User:          sshPasswordAuthConfig.Username,
		Auth:          []ssh.AuthMethod{ssh.Password(sshPasswordAuthConfig.Password)},
		ClientVersion: sshPasswordAuthConfig.ClientVersion,
		Timeout:       sshPasswordAuthConfig.Timeout,
	}
	// TODO: Implement support for using a given host key to validate the SSH
	// server.
	//
	// sshConfig.HostKeyCallback = ssh.FixedHostKey()
	sshConfig.HostKeyCallback = ssh.InsecureIgnoreHostKey() // nolint:gosec

	client, conn, err := newClient(loginCtx, sshPasswordAuthConfig, sshConfig, logger)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"failed to login to %s: %w",
			sshPasswordAuthConfig.Server,
			err,
		)
	}

	session, err := client.NewSession()
	if err != nil {
		if closeErr := client.Close(); closeErr != nil {
			return nil, nil, fmt.Errorf(
				"error closing connection to server: %v: %w",
				err,
				ErrClientSessionFailed,
			)
		}

		return nil, nil, fmt.Errorf(
			"%v: %w",
			err,
			ErrClientSessionFailed,
		)
	}

	// Restore the caller's deadline (or clear it if the caller supplied none)
	// once the session is established so subsequent operations are not bound by
	// a shorter login timeout.
	if sshPasswordAuthConfig.Timeout > 0 {
		restoreDeadline := time.Time{}
		if callerHasDeadline {
			restoreDeadline = callerDeadline
		}
		if deadlineErr := conn.SetDeadline(restoreDeadline); deadlineErr != nil {
			_ = session.Close()
			_ = client.Close()
			return nil, nil, fmt.Errorf(
				"failed to restore connection deadline for %s: %w",
				sshPasswordAuthConfig.Server,
				deadlineErr,
			)
		}
	}

	return client, session, nil
}
