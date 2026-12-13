package main

import (
	"testing"

	"github.com/wolfeidau/gonk/examples/shared-go/greeting"
)

func TestGreetingIntegration(t *testing.T) {
	if got := greeting.Format("buildkite"); got != "hello, buildkite" {
		t.Fatalf("got %q, want %q", got, "hello, buildkite")
	}
}
