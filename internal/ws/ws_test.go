package ws

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestWebSocketRoundTripAndConcurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			t.Errorf("upgrade error: %v", err)
			return
		}
		defer conn.Close()

		for {
			op, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if op == OpText {
				_ = conn.WriteText(msg)
			} else if op == OpBinary {
				_ = conn.WriteBinary(msg)
			}
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	client, err := Dial(addr, "/")
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer client.Close()

	// Text message
	if err := client.WriteText([]byte("vfo:0,0,14074000;")); err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	op, got, err := client.ReadMessage()
	if err != nil || op != OpText || string(got) != "vfo:0,0,14074000;" {
		t.Fatalf("text echo failed: op=%d got=%q err=%v", op, string(got), err)
	}

	// Larger binary payload (>125 bytes, 16-bit extended length)
	bin := bytes.Repeat([]byte{0xAA, 0x55, 0x01, 0x02}, 1024)
	if err := client.WriteBinary(bin); err != nil {
		t.Fatalf("WriteBinary failed: %v", err)
	}
	op, got, err = client.ReadMessage()
	if err != nil || op != OpBinary || !bytes.Equal(got, bin) {
		t.Fatalf("binary echo failed: op=%d len=%d err=%v", op, len(got), err)
	}

	// Concurrent writes check (verifies writeMu under -race)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = client.WriteText([]byte("ready;"))
		}(i)
	}
	wg.Wait()
	for i := 0; i < 20; i++ {
		op, got, err := client.ReadMessage()
		if err != nil || op != OpText || string(got) != "ready;" {
			t.Fatalf("concurrent echo %d failed: op=%d got=%q err=%v", i, op, string(got), err)
		}
	}
}
