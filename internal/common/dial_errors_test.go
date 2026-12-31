package common

import (
	"errors"
	"net"
	"testing"
)

func TestConnRefused(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	conn, err := net.Dial("tcp", addr)
	if err == nil {
		_ = conn.Close()
		t.Fatal("connected to a closed port")
	}
	if !errors.Is(err, ConnRefused) {
		t.Errorf("Dial = %v, want ConnRefused", err)
	}
}
