//go:build linux

package web

import (
	"context"
	"testing"
)

// 192.0.2.0/24 is TEST-NET-1: no interface of the test host has it.
func TestListenBindsAddressThatDoesNotExistYet(t *testing.T) {
	ln, err := Listen(context.Background(), "192.0.2.1:0")
	if err != nil {
		t.Fatalf("freebind listen: %v", err)
	}
	ln.Close()
}
