package redact

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

func TestMasksInSingleWrite(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, "hunter2-secret")
	w.Write([]byte("password=hunter2-secret end\n"))
	w.Close()
	if got, want := buf.String(), "password=*** end\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSplitAcrossWrites(t *testing.T) {
	secret := "abcdefghij"
	for cut := 1; cut < len(secret); cut++ {
		var buf bytes.Buffer
		w := NewWriter(&buf, secret)
		w.Write([]byte("x " + secret[:cut]))
		w.Write([]byte(secret[cut:] + " y"))
		w.Close()
		if got, want := buf.String(), "x *** y"; got != want {
			t.Fatalf("cut %d: got %q want %q", cut, got, want)
		}
	}
}

func TestByteAtATime(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, "s3cr3tvalue")
	for _, b := range []byte("a s3cr3tvalue b s3cr3tvalue") {
		w.Write([]byte{b})
	}
	w.Close()
	if got, want := buf.String(), "a *** b ***"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestOverlappingLongestFirst(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, "token", "token-extended")
	w.Write([]byte("a token-extended b token c"))
	w.Close()
	if got, want := buf.String(), "a *** b *** c"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestNoLeakOnFlush(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, "topsecret")
	w.Write([]byte("value=topsecret"))
	if strings.Contains(buf.String(), "topsecret") {
		t.Fatalf("leak before flush: %q", buf.String())
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "value=***"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestNoSecretsPassesThrough(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.Write([]byte("hello"))
	if buf.String() != "hello" {
		t.Fatalf("got %q", buf.String())
	}
}

func TestAddLaterAndEmptyIgnored(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.Add("", "later-secret")
	w.Write([]byte("x later-secret"))
	w.Close()
	if got, want := buf.String(), "x ***"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestConcurrentAddAndWrite(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); w.Add("concurrent-secret") }()
		go func() { defer wg.Done(); w.Write([]byte("line\n")) }()
	}
	wg.Wait()
	w.Close()
}
