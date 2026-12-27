package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// hole is a TCP proxy that can go silent: the connections it has stop
// carrying anything, without being closed, as when a network drops them
// without a word. New connections carry on.
type hole struct {
	ln     net.Listener
	silent atomic.Bool
	conns  atomic.Int32
}

func newHole(t *testing.T, target string) *hole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hole{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			h.conns.Add(1)
			bornSilent := h.silent.Load()
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			pipe := func(dst, src net.Conn) {
				defer dst.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if err != nil {
						return
					}
					if h.silent.Load() && !bornSilent {
						continue
					}
					dst.Write(buf[:n])
				}
			}
			go pipe(up, c)
			go pipe(c, up)
		}
	}()
	return h
}

// TestMCPDeadConnection: the HTTP/2 connection to the hub goes dead without a
// word (issue #19); a call on it is soon tried again on a new one, not left
// to wait till it times out.
func TestMCPDeadConnection(t *testing.T) {
	defer func(p time.Duration) { hubPing = p }(hubPing)
	hubPing = 300 * time.Millisecond
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Proto+" "+r.Method+" "+r.URL.Path+" "+r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.Write([]byte(`{"id":12}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	h := newHole(t, srv.Listener.Addr().String())
	tr := hubTransport()
	tr.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
	c := &agentClient{hub: "https://" + h.ln.Addr().String(), token: "t", http: &http.Client{Transport: tr}}
	if err := c.call("GET", "whoami", nil, nil); err != nil {
		t.Fatal(err)
	}
	h.silent.Store(true)
	start := time.Now()
	out, err := c.tool("send_message", json.RawMessage(`{"to":"builder","text":"hi"}`))
	took := time.Since(start)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || took > 5*time.Second || h.conns.Load() != 2 {
		t.Errorf("send: %q, %v, after %v, over %d connections", out, err, took, h.conns.Load())
	}
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "HTTP/2.0 GET") || !strings.HasPrefix(seen[1], "HTTP/2.0 POST /api/agent/send ") {
		t.Errorf("hub saw %q", seen)
	}
}

// TestMCPConcurrent: a call waiting on the hub doesn't hold up another.
func TestMCPConcurrent(t *testing.T) {
	release := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		if r.URL.Path == "/api/agent/send" {
			<-release
			w.Write([]byte(`{"id":12}`))
			return
		}
		w.Write([]byte(`[]`))
	}))
	defer hub.Close()
	defer close(release)
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	in, toServer := io.Pipe()
	fromServer, out := io.Pipe()
	go serveMCP(in, out, c)
	defer toServer.Close()
	answers := bufio.NewScanner(fromServer)
	io.WriteString(toServer, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"builder","text":"hi"}}}`+"\n")
	io.WriteString(toServer, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`+"\n")
	got := make(chan string, 2)
	go func() {
		for answers.Scan() {
			got <- answers.Text()
		}
	}()
	select {
	case a := <-got:
		if !strings.Contains(a, `"id":2`) {
			t.Errorf("first answer: %s", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("list_agents waited for send_message")
	}
	release <- struct{}{}
	select {
	case a := <-got:
		if !strings.Contains(a, `"id":1`) || !strings.Contains(a, "#12") {
			t.Errorf("second answer: %s", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer to send_message")
	}
}

// TestHostSilence: a hub connection that goes quiet (no answers to pings) is
// taken for dead and replaced.
func TestHostSilence(t *testing.T) {
	defer func(p, s time.Duration) { hostPing, hostSilence = p, s }(hostPing, hostSilence)
	hostPing, hostSilence = 100*time.Millisecond, 700*time.Millisecond
	var pings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for { // reads, never answers
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(b) == "ping" {
				pings.Add(1)
			}
		}
	}))
	defer srv.Close()
	h, err := newHost(hostConfig{Hub: srv.URL, Token: "chit_host_x", IdleTimeout: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	h.limitsProbed = time.Now() // no runtimes asked about their limits
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	err = h.connect(ctx)
	took := time.Since(start)
	t.Logf("connect ended after %v: %v", took, err)
	if err == nil || !strings.Contains(err.Error(), "no word from the hub") || took > 3*time.Second || pings.Load() < 3 {
		t.Errorf("connect: %v, after %v, %d pings", err, took, pings.Load())
	}
}
