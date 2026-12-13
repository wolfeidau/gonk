package greeting_test

import (
	"testing"

	"github.com/wolfeidau/gonk/examples/shared-go/greeting"
)

func TestFormat(t *testing.T) {
	if got := greeting.Format("gonk"); got != "hello, gonk" {
		t.Fatalf("got %q, want %q", got, "hello, gonk")
	}
	if got := greeting.Format("  "); got != "hello, world" {
		t.Fatalf("got %q, want %q", got, "hello, world")
	}
}
