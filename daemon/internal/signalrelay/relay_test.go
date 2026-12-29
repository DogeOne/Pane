package signalrelay

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const id = "1234567890123456789012345678901234567890123"
const body = `{"v":1,"nonce":"AAAAAAAAAAAAAAAA","ciphertext":"AAAAAAAAAAAAAAAAAAAAAA"}`

func path(id string) string { return "/v1/signal/channels/" + id + "/messages" }
func call(s *Relay, ip, method, p, data string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, p, strings.NewReader(data))
	req.RemoteAddr = ip + ":5000"
	res := httptest.NewRecorder()
	s.ServeHTTP(res, req)
	return res
}
func TestAPI(t *testing.T) {
	s := New(Config{})
	health := call(s, "127.0.0.1", "GET", "/healthz", "")
	if health.Code != 200 || health.Body.String() != `{"ok":true}` {
		t.Fatal(health)
	}
	for _, tc := range []struct {
		method, p, data string
		status          int
	}{
		{"POST", path(id[:42]), body, 400}, {"POST", path(id[:42] + "="), body, 400},
		{"POST", path(id), strings.Repeat(" ", MaxBody+1), 413},
		{"POST", path(id), strings.Replace(body, "1", "2", 1), 400},
		{"POST", path(id), strings.Replace(body, "A", "=", 1), 400},
		{"POST", path(id), strings.Replace(body, "AA", "A", 1), 400},
		{"POST", path(id), strings.Replace(body, `"v":`, `"v":1,"v":`, 1), 400},
		{"POST", path(id), strings.Replace(body, "}", `,"content":{}}`, 1), 400},
		{"POST", path(id), body + "{}", 400}, {"POST", path(id), "null", 400},
		{"POST", path(id), strings.Replace(body, `AA"}`, `"}`, 1), 400},
		{"GET", path(id) + "?after=-1", "", 400}, {"GET", path(id) + "?after=18446744073709551616", "", 400},
		{"GET", path(id) + "?wait=26", "", 400}, {"GET", path(id) + "?wait=1&wait=0", "", 400},
		{"GET", path(id) + "?after=", "", 400}, {"DELETE", path(id), "", 405},
	} {
		if got := call(s, "127.0.0.1", tc.method, tc.p, tc.data).Code; got != tc.status {
			t.Fatal(tc.p, got, tc.status)
		}
	}
	if got := call(s, "127.0.0.1", "GET", path(id), "").Body.String(); got != `{"messages":[]}` {
		t.Fatal(got)
	}
	if got := call(s, "127.0.0.1", "POST", path(id), body+strings.Repeat(" ", MaxBody-len(body))).Code; got != 201 {
		t.Fatal(got)
	}
}

func TestExpiryFIFOAndEviction(t *testing.T) {
	s := New(Config{MaxChannels: 2, MaxPerChannel: 2, TTL: time.Second})
	if New(Config{TTL: 5 * time.Minute}).cfg.TTL != 120*time.Second {
		t.Fatal("TTL maximum")
	}
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	post := func(key string) Receipt {
		var receipt Receipt
		res := call(s, "127.0.0.1", "POST", path(key), body)
		if res.Code != 201 || json.Unmarshal(res.Body.Bytes(), &receipt) != nil || receipt.Expires != now.Add(10*time.Second) {
			t.Fatal(res.Body)
		}
		now = now.Add(time.Millisecond)
		return receipt
	}
	for seq := uint64(1); seq <= 3; seq++ {
		if post(id).Seq != seq {
			t.Fatal("sequence")
		}
	}
	var batch Batch
	res := call(s, "127.0.0.1", "GET", path(id), "")
	if err := json.Unmarshal(res.Body.Bytes(), &batch); err != nil || len(batch.Messages) != 2 || batch.Messages[0].Seq != 2 || batch.Messages[1].Received.IsZero() || !batch.Messages[0].Envelope.Valid() {
		t.Fatal(res.Body)
	}
	if batch, _ := s.read(id, 2, false); len(batch.Messages) != 1 || batch.Messages[0].Seq != 3 {
		t.Fatal(batch)
	}
	post("a" + id[1:])
	post("b" + id[1:])
	if len(s.boxes) != 2 || s.boxes[id] != nil {
		t.Fatal("oldest retained")
	}
	now = now.Add(11 * time.Second)
	if batch, _ := s.read("a"+id[1:], 0, false); len(batch.Messages) != 0 {
		t.Fatal(batch)
	}
	now = now.Add(time.Minute)
	s.Sweep()
	if len(s.boxes) != 0 {
		t.Fatal("idle data retained")
	}
}

func TestLimits(t *testing.T) {
	for _, sameIP := range []bool{false, true} {
		s := New(Config{MaxChannels: 1})
		now := time.Now()
		s.now = func() time.Time { return now }
		ip, key := "127.0.0.1", id
		count := 48
		if sameIP {
			count = 100
		}
		for i := 0; i <= count; i++ {
			if sameIP {
				key = string(rune('a'+i%5)) + id[1:]
			} else {
				ip = "127.0.0." + string(rune('1'+i%5))
			}
			got := call(s, ip, "POST", path(key), body).Code
			if i < count && got != 201 || i == count && got != 429 {
				t.Fatal(i, got)
			}
		}
		now = now.Add(time.Second)
		if got := call(s, ip, "GET", path(key), "").Code; got != 200 {
			t.Fatal(got)
		}
	}
}

func TestLongPoll(t *testing.T) {
	for _, disconnect := range []bool{true, false} {
		s := New(Config{})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", path(id)+"?wait=25", nil)
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { res := httptest.NewRecorder(); s.ServeHTTP(res, req); result <- res }()
		for {
			s.mu.Lock()
			waiting := s.boxes[id] != nil
			s.mu.Unlock()
			if waiting {
				break
			}
			if ctx.Err() != nil {
				t.Fatal("poll did not start")
			}
			time.Sleep(time.Millisecond)
		}
		if disconnect {
			cancel()
		} else if call(s, "127.0.0.1", "POST", path(id), body).Code != 201 {
			t.Fatal("post")
		}
		select {
		case res := <-result:
			if disconnect && res.Body.Len() != 0 || !disconnect && (res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"seq":1`)) {
				t.Fatal(res.Body)
			}
		case <-time.After(time.Second):
			t.Fatal("poll blocked")
		}
	}
}

func TestLongPollDeadline(t *testing.T) {
	s := New(Config{})
	start := time.Now()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call(s, "127.0.0.1", "GET", path(id)+"?after=5&wait=1", "") }()
	time.Sleep(30 * time.Millisecond)
	call(s, "127.0.0.1", "POST", path(id), body)
	select {
	case res := <-done:
		if time.Since(start) < 900*time.Millisecond || res.Code != 200 || res.Body.String() != `{"messages":[]}` {
			t.Fatal("stale sequence woke poll", res.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poll exceeded deadline")
	}
}

func TestMailboxBootHeader(t *testing.T) {
	a, b := New(Config{}), New(Config{})
	first := call(a, "127.0.0.1", "POST", path(id), body).Header().Get(BootHeader)
	raw, err := hex.DecodeString(first)
	if err != nil || len(raw) != 16 || first != call(a, "127.0.0.1", "GET", path(id), "").Header().Get(BootHeader) {
		t.Fatal(first)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", path(id)+"?after=999&wait=25", nil)
	req.Header.Set(BootHeader, first)
	res := httptest.NewRecorder()
	b.ServeHTTP(res, req)
	if res.Header().Get(BootHeader) == first || res.Body.String() != `{"messages":[]}` || ctx.Err() != nil {
		t.Fatal(res)
	}
}
