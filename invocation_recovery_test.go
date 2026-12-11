package flyedge

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/compfly-ai/flyedge-go/simulation"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecoveryClassificationPreservesAuthorization(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity} {
		if retryInvocationRecovery(&InvocationHTTPError{StatusCode: code}) {
			t.Fatalf("retrying terminal HTTP %d", code)
		}
	}
	for _, code := range []int{409, 429, 500, 503} {
		if !retryInvocationRecovery(&InvocationHTTPError{StatusCode: code}) {
			t.Fatalf("not retrying transient HTTP %d", code)
		}
	}
	for _, err := range []error{ErrConnectionRevoked, ErrConnectionExpired, context.Canceled, errors.New("malformed response")} {
		if retryInvocationRecovery(err) {
			t.Fatalf("retrying terminal error %v", err)
		}
	}
}
func TestRecoveryBackoffIsBounded(t *testing.T) {
	for attempt := uint64(1); attempt < 100; attempt++ {
		d := invocationRecoveryDelay(attempt)
		if d < 500*time.Millisecond || d > 30*time.Second {
			t.Fatalf("invalid backoff %v", d)
		}
	}
}

func TestRecoverySurvivesPendingHandshakeAndKeepsSessionAlive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	id := strings.Repeat("a", 32)
	expiry := time.Now().Add(time.Minute)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.URL.Path != "/v1/flyedge/invocations/"+id+"/recover" {
				t.Error("recovery attempted ordinary registration")
				w.WriteHeader(400)
				return
			}
			if r.Header.Get("X-CompFly-Signature") == "" {
				t.Error("unsigned recovery")
			}
			if attempts.Add(1) == 1 {
				w.WriteHeader(409)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "token": "rotated", "expires_at": expiry, "recovery_protocol_version": 1})
			return
		}
		if r.Header.Get("Authorization") != "Bearer rotated" {
			t.Error("missing rotated token")
		}
		w.Header().Set("Cf-Ray", "fixture-edge")
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		wsjson.Write(ctx, ws, invocationFrame{Type: "ready"})
		ws.Read(ctx)
	}))
	defer server.Close()
	g, err := New(Config{APIURL: server.URL, DID: "did:compfly:org:agent", KeyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	c := &InvocationConnection{}
	lease, err := c.recover(ctx, g, InvocationOptions{AllowInsecureLoopback: true, LeaseDuration: time.Minute}, &invocationLease{id: id, recoveryProtocol: 1, expiresAt: expiry.Add(-10 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.cancel()
	defer lease.ws.CloseNow()
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
	if err := lease.ctx.Err(); err != nil {
		t.Fatalf("recovered session was canceled on return: %v", err)
	}
	lease.ws.CloseRead(lease.ctx)
	if err := lease.ws.Ping(lease.ctx); err != nil {
		t.Fatalf("recovered socket unusable: %v", err)
	}
}

func TestRecoveryStopsBeforeAttemptWhenCanceledOrExpired(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		expiry := time.Now().Add(time.Minute)
		want := error(context.Canceled)
		if expired {
			expiry = time.Now().Add(-time.Second)
			want = ErrConnectionExpired
		} else {
			cancel()
		}
		c := &InvocationConnection{}
		// A recovery attempt would dereference this nil Guard and fail the test.
		_, err := c.recover(ctx, nil, InvocationOptions{}, &invocationLease{expiresAt: expiry})
		cancel()
		if !errors.Is(err, want) {
			t.Fatalf("error=%v, want %v", err, want)
		}
	}
}

func TestRecoveryIsAutomaticAndDoesNotReplayInterruptedWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	id := strings.Repeat("b", 32)
	expiry := time.Now().Add(time.Minute)
	var registrations, recoveries, sockets, calls atomic.Int32
	canceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			switch r.URL.Path {
			case "/v1/flyedge/invocations":
				registrations.Add(1)
				if body["auto_reconnect"] != true {
					t.Error("automatic recovery not requested")
				}
			case "/v1/flyedge/invocations/" + id + "/recover":
				recoveries.Add(1)
				if len(body) != 2 || body["nonce"] == nil || body["previous_token"] != "fixture" {
					t.Error("recovery must send fresh nonce and current-token proof")
				}
			default:
				t.Error("unexpected registration path")
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "token": "fixture", "expires_at": expiry, "recovery_protocol_version": 1})
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		wsjson.Write(ctx, ws, invocationFrame{Type: "ready"})
		n := sockets.Add(1)
		requestID := "interrupted"
		if n == 2 {
			requestID = "recovered"
		}
		sendInvocation(ctx, ws, requestID, "hello", PurposePlayground)
		var frame invocationFrame
		if err := wsjson.Read(ctx, ws, &frame); err != nil || frame.Type != "delta" {
			t.Errorf("delta: %+v %v", frame, err)
			return
		}
		if n == 1 {
			return
		}
		if err := wsjson.Read(ctx, ws, &frame); err != nil || frame.Type != "completed" {
			t.Errorf("completion: %+v %v", frame, err)
			return
		}
		wsjson.Write(ctx, ws, invocationFrame{Type: "revoked"})
		ws.Read(ctx)
	}))
	defer server.Close()
	g, err := New(Config{APIURL: server.URL, DID: "did:compfly:org:agent", KeyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	c, err := g.ServeInvocations(ctx, InvocationOptions{Name: "test", Environment: "dev", Purposes: []InvocationPurpose{PurposePlayground}, AllowInsecureLoopback: true}, func(ctx context.Context, r InvocationRequest, w InvocationWriter) error {
		calls.Add(1)
		if err := w.TextDelta(ctx, "started"); err != nil {
			return err
		}
		if r.ID == "interrupted" {
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); !errors.Is(err, ErrConnectionRevoked) {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("interrupted handler not canceled")
	}
	if registrations.Load() != 1 || recoveries.Load() != 1 || sockets.Load() != 2 || calls.Load() != 2 {
		t.Fatalf("registrations=%d recoveries=%d sockets=%d calls=%d", registrations.Load(), recoveries.Load(), sockets.Load(), calls.Load())
	}
}

func TestRecoveryConflictsDoNotGrowOutageBackoff(t *testing.T) {
	for i := 0; i < 30; i++ {
		d := invocationRecoveryRetryDelay(10, &InvocationHTTPError{StatusCode: 409})
		if d < 500*time.Millisecond || d > time.Second {
			t.Fatalf("conflict delay=%v", d)
		}
	}
	if d := invocationRecoveryRetryDelay(10, &InvocationHTTPError{StatusCode: 503}); d < 15*time.Second {
		t.Fatalf("outage retry too aggressive: %v", d)
	}
}

func TestRecoveryV2RetainsHandlerAndCompletionUntilAck(t *testing.T) {
	for _, mode := range []string{"offline", "active", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) { testRecoveryV2(t, mode) })
	}
}

func testRecoveryV2(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	id := strings.Repeat("c", 32)
	expiry := time.Now().Add(time.Minute)
	var sockets, calls, nextCalls, registrations atomic.Int32
	finish := make(chan struct{})
	request := InvocationRequest{ID: "once", Purpose: PurposePlayground, SessionID: "eval:run:scenario", RunID: "run", Deadline: time.Now().Add(8 * time.Second), ScenarioPlan: json.RawMessage(`{"id":"plan","session_id":"eval:run:scenario","step_id":"turn_1","overrides":[]}`)}
	outcome, outcomeError := "completed", ""
	if mode == "cancel" {
		outcome, outcomeError = "failed", context.Canceled.Error()
	}
	if mode == "deadline" {
		outcome, outcomeError = "failed", context.DeadlineExceeded.Error()
		request.Deadline = time.Now().Add(time.Second)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			if r.Header.Get("X-CompFly-Signature") == "" {
				t.Error("unsigned request")
			}
			switch r.URL.Path {
			case "/v1/flyedge/invocations":
				registrations.Add(1)
				if body["recovery_protocol_version"] != float64(2) {
					t.Error("in-flight recovery not offered")
				}
			case "/v1/flyedge/invocations/" + id + "/recover":
				if mode == "deadline" && time.Now().Before(request.Deadline) {
					select {
					case <-time.After(time.Until(request.Deadline) + 20*time.Millisecond):
					case <-ctx.Done():
						return
					}
				}
				if len(body) != 2 || body["previous_token"] != "fixture" || body["nonce"] == nil {
					t.Error("recovery changed authorization")
				}
			default:
				t.Error("unexpected request path")
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "token": "fixture", "expires_at": expiry, "recovery_protocol_version": 2})
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		read := func() (invocationFrame, bool) {
			var f invocationFrame
			if err := wsjson.Read(ctx, ws, &f); err != nil {
				t.Error(err)
				return f, false
			}
			return f, true
		}
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "ready"})
		n := sockets.Add(1)
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "invoke", Request: &request})
		if n == 1 {
			f, ok := read()
			if !ok {
				return
			}
			if f.Text != "started" {
				t.Errorf("initial output: %+v", f)
			}
			_ = ws.CloseNow()
			if mode == "offline" {
				close(finish)
			}
			return
		}
		released := false
		for {
			f, ok := read()
			if !ok {
				return
			}
			if f.Type == "output" {
				if n == 2 && mode == "active" && !released {
					released = true
					close(finish)
				}
				if n == 2 && mode == "cancel" {
					_ = wsjson.Write(ctx, ws, invocationFrame{Type: "cancel", ID: "once"})
				}
				continue
			}
			if f.Type != outcome || f.Error != outcomeError || f.ID != "once" || f.Text != func() string {
				if mode == "cancel" || mode == "deadline" {
					return "started"
				}
				return "started; finished offline"
			}() {
				t.Errorf("retained result: %+v", f)
				return
			}
			if f.ScenarioSnapshot["plan_id"] != "plan" || f.ScenarioSnapshot["complete"] != true {
				t.Errorf("lost scenario evidence: %+v", f)
				return
			}
			break
		}
		if n == 2 {
			return
		} // Lose the acknowledgement and receive the same result again.
		if n != 3 {
			t.Error("unexpected additional reconnect")
			return
		}
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "ack", ID: "once"})
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "invoke", Request: &request})
		for {
			f, ok := read()
			if !ok {
				return
			}
			if f.Type == outcome && f.Error == outcomeError {
				continue
			} // Redelivery may race the initial cached completion.
			if f.Type != "failed" || f.Error != "duplicate invocation" {
				t.Errorf("duplicate after ack: %+v", f)
			}
			break
		}
		next := InvocationRequest{ID: "next", Purpose: PurposePlayground, SessionID: "next-session", Deadline: time.Now().Add(time.Second)}
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "invoke", Request: &next})
		var empty map[string]json.RawMessage
		if err := wsjson.Read(ctx, ws, &empty); err != nil {
			t.Error(err)
			return
		}
		if string(empty["type"]) != `"completed"` || string(empty["text"]) != `""` {
			t.Errorf("empty completion must carry text for v2: %s", empty)
			return
		}
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "ack", ID: "next"})
		_ = wsjson.Write(ctx, ws, invocationFrame{Type: "revoked"})
		_, _, _ = ws.Read(ctx)
	}))
	defer server.Close()
	g, err := New(Config{APIURL: server.URL, DID: "did:compfly:org:agent", KeyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.simCtl = simulation.New("test")
	c, err := g.ServeInvocations(ctx, InvocationOptions{Environment: "dev", Purposes: []InvocationPurpose{PurposePlayground}, AllowInsecureLoopback: true}, func(ctx context.Context, r InvocationRequest, w InvocationWriter) error {
		if r.ID == "next" {
			nextCalls.Add(1)
			return nil
		}
		calls.Add(1)
		if err := w.TextDelta(ctx, "started"); err != nil {
			return err
		}
		select {
		case <-finish:
		case <-ctx.Done():
			return ctx.Err()
		}
		return w.TextDelta(ctx, "; finished offline")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); !errors.Is(err, ErrConnectionRevoked) {
		t.Fatalf("connection: %v", err)
	}
	if calls.Load() != 1 || nextCalls.Load() != 1 || registrations.Load() != 1 || sockets.Load() != 3 {
		t.Fatalf("calls=%d registrations=%d sockets=%d", calls.Load(), registrations.Load(), sockets.Load())
	}
}
