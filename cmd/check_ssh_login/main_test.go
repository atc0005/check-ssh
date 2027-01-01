// Copyright 2023 Adam Chalkley
//
// https://github.com/atc0005/check-ssh
//
// Licensed under the MIT License. See LICENSE file in the project root for
// full license information.

package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/atc0005/go-nagios"
)

func TestTimeoutContext(t *testing.T) {
	t.Parallel()

	t.Run("zero disables deadline", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := timeoutContext(context.Background(), 0)
		defer cancel()

		if _, ok := ctx.Deadline(); ok {
			t.Fatal("expected no deadline for zero timeout")
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("expected active context for zero timeout, got: %v", err)
		}
	})

	t.Run("positive sets deadline", func(t *testing.T) {
		t.Parallel()

		timeout := 2 * time.Second
		before := time.Now()
		ctx, cancel := timeoutContext(context.Background(), timeout)
		defer cancel()

		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("expected deadline for positive timeout")
		}
		if deadline.Before(before.Add(timeout / 2)) {
			t.Fatalf("deadline %v is unexpectedly early (timeout %v)", deadline, timeout)
		}
	})
}

// TestEmptyClientPerfDataAndConstructedPluginProducesDefaultTimeMetric
// asserts that omitted performance data from client code produces a default
// time metric when using the Plugin constructor.
func TestEmptyClientPerfDataAndConstructedPluginProducesDefaultTimeMetric(t *testing.T) {
	t.Parallel()

	// Setup Plugin type the same way that client code using the
	// constructor would.
	plugin := nagios.NewPlugin()

	// Performance Data metrics are not emitted if we do not supply a
	// ServiceOutput value.
	plugin.ServiceOutput = "TacoTuesday"

	var outputBuffer strings.Builder

	plugin.SetOutputTarget(&outputBuffer)

	// os.Exit calls break tests
	plugin.SkipOSExit()

	// Process exit state, emit output to our output buffer.
	plugin.ReturnCheckResults()

	want := fmt.Sprintf(
		"%s | %s",
		plugin.ServiceOutput,
		"'time'=",
	)

	got := outputBuffer.String()

	if !strings.Contains(got, want) {
		t.Errorf("ERROR: Plugin output does not contain the expected time metric")
		t.Errorf("\nwant %q\ngot %q", want, got)
	} else {
		t.Logf("OK: Emitted performance data contains the expected time metric.")
	}
}
