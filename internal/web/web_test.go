package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"opiz3-router/internal/fonts"
	"opiz3-router/internal/setup"
	"opiz3-router/internal/state"
)

func TestStatusEndpoint(t *testing.T) {
	store := state.NewStore()
	store.Update(func(s *state.Snapshot) { s.Modem.NetworkType = "LTE" })
	srv := httptest.NewServer(NewHandler(store, Options{}))
	defer srv.Close()

	res, e := http.Get(srv.URL + "/api/status")
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	if res.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("missing security headers")
	}
	var snap state.Snapshot
	if e = json.NewDecoder(res.Body).Decode(&snap); e != nil {
		t.Fatal(e)
	}
	if snap.Modem.NetworkType != "LTE" {
		t.Fatalf("modem = %+v", snap.Modem)
	}
}

func TestIndexIsServed(t *testing.T) {
	srv := httptest.NewServer(NewHandler(state.NewStore(), Options{}))
	defer srv.Close()
	for _, path := range []string{"/", "/app.js", "/app.css"} {
		res, e := http.Get(srv.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, res.StatusCode)
		}
	}
}

func TestBasicAuth(t *testing.T) {
	srv := httptest.NewServer(NewHandler(state.NewStore(), Options{Username: "admin", Password: "secret"}))
	defer srv.Close()

	for _, tc := range []struct {
		user, pass string
		want       int
	}{
		{"", "", http.StatusUnauthorized},
		{"admin", "wrong", http.StatusUnauthorized},
		{"other", "secret", http.StatusUnauthorized},
		{"admin", "secret", http.StatusOK},
	} {
		req, _ := http.NewRequest("GET", srv.URL+"/api/status", nil)
		if tc.user != "" {
			req.SetBasicAuth(tc.user, tc.pass)
		}
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s/%s: got %d, want %d", tc.user, tc.pass, res.StatusCode, tc.want)
		}
	}
}

func TestEventStream(t *testing.T) {
	store := state.NewStore()
	srv := httptest.NewServer(NewHandler(store, Options{MinEventInterval: time.Millisecond}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/events", nil)
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}

	events := make(chan state.Snapshot)
	go func() {
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var s state.Snapshot
				if json.Unmarshal([]byte(data), &s) == nil {
					events <- s
				}
			}
		}
	}()

	// The first event is the current state, sent on connect.
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("no initial event")
	}
	store.Update(func(s *state.Snapshot) { s.System.Hostname = "opiz3" })
	for {
		select {
		case s := <-events:
			if s.System.Hostname == "opiz3" {
				return
			}
		case <-ctx.Done():
			t.Fatal("update was not streamed")
		}
	}
}

type fakeSwitcher struct {
	modes        []string
	kept, undone int
	err          error
}

func (f *fakeSwitcher) SetEthernetMode(m string) error { f.modes = append(f.modes, m); return f.err }
func (f *fakeSwitcher) KeepSwitch() error              { f.kept++; return f.err }
func (f *fakeSwitcher) UndoSwitch() error              { f.undone++; return f.err }

func post(t *testing.T, h http.Handler, path, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "http://172.16.0.1"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestNetworkActions(t *testing.T) {
	sw := &fakeSwitcher{}
	h := NewHandler(state.NewStore(), Options{Network: sw})

	if rec := post(t, h, "/api/network/ethernet-mode", `{"mode":"lan"}`, map[string]string{"Origin": "http://172.16.0.1", "Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusAccepted {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body)
	}
	post(t, h, "/api/network/keep", `{}`, nil)
	post(t, h, "/api/network/undo", `{}`, nil)
	if len(sw.modes) != 1 || sw.modes[0] != "lan" || sw.kept != 1 || sw.undone != 1 {
		t.Fatalf("switcher calls = %+v", sw)
	}

	sw.err = errors.New("keep or undo the last switch first")
	rec := post(t, h, "/api/network/ethernet-mode", `{"mode":"uplink"}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "keep or undo") {
		t.Fatalf("error not passed on: %d %s", rec.Code, rec.Body)
	}
}

func TestNetworkActionsRefuseForeignRequests(t *testing.T) {
	sw := &fakeSwitcher{}
	h := NewHandler(state.NewStore(), Options{Network: sw})
	for name, header := range map[string]map[string]string{
		"form post":       {"Content-Type": "application/x-www-form-urlencoded"},
		"no content type": {"Content-Type": ""},
		"cross-site":      {"Sec-Fetch-Site": "cross-site"},
		"other origin":    {"Origin": "http://evil.example"},
		"dns rebinding":   {"Host": "evil.example"},
	} {
		req := httptest.NewRequest("POST", "http://172.16.0.1/api/network/ethernet-mode", strings.NewReader(`{"mode":"lan"}`))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			if k == "Host" {
				req.Host = v
			} else if v == "" {
				req.Header.Del(k)
			} else {
				req.Header.Set(k, v)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
	if len(sw.modes) != 0 {
		t.Fatalf("a refused request reached the switcher: %v", sw.modes)
	}
}

func TestNetworkActionsNeedSwitcher(t *testing.T) {
	h := NewHandler(state.NewStore(), Options{})
	if rec := post(t, h, "/api/network/keep", `{}`, nil); rec.Code == http.StatusAccepted {
		t.Fatal("action accepted without a switcher")
	}
}

type fakeDisplay struct {
	powers []bool
	wakes  []bool
	err    error
}

func (f *fakeDisplay) SetDisplayPower(on bool) error {
	f.powers = append(f.powers, on)
	return f.err
}

func (f *fakeDisplay) SetWakeOnNotification(enabled bool) error {
	f.wakes = append(f.wakes, enabled)
	return f.err
}

func TestDisplayPowerAction(t *testing.T) {
	d := &fakeDisplay{}
	h := NewHandler(state.NewStore(), Options{Display: d})
	if rec := post(t, h, "/api/display/power", `{"powered":false}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if rec := post(t, h, "/api/display/power", `{"enabled":true}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if rec := post(t, h, "/api/display/power", `{"invalid":123}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("missing powered: status %d", rec.Code)
	}
	if rec := post(t, h, "/api/display/power", `{"powered":true}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: status %d", rec.Code)
	}
	if len(d.powers) != 2 || d.powers[0] != false || d.powers[1] != true {
		t.Fatalf("powers = %v", d.powers)
	}

	if rec := post(t, h, "/api/display/wake-on-notification", `{"enabled":true}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("wake status %d %s", rec.Code, rec.Body)
	}
	if len(d.wakes) != 1 || d.wakes[0] != true {
		t.Fatalf("wakes = %v", d.wakes)
	}
}

type fakeWiFi struct {
	s       setup.Settings
	updates []setup.Settings
	err     error
}

func (f *fakeWiFi) Settings() setup.Settings { return f.s }

func (f *fakeWiFi) Update(_ context.Context, s setup.Settings) error {
	f.updates = append(f.updates, s)
	return f.err
}

func TestWiFiSettings(t *testing.T) {
	w := &fakeWiFi{s: setup.Settings{SSID: "Home", PassphraseSet: true, Channel: 6}}
	h := NewHandler(state.NewStore(), Options{WiFi: w})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://172.16.0.1/api/wifi", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "passphrase\":\"") {
		t.Fatalf("GET: status %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"ssid":"Home"`) || !strings.Contains(rec.Body.String(), `"passphrase_set":true`) {
		t.Fatalf("GET body = %s", rec.Body)
	}

	if rec := post(t, h, "/api/wifi", `{"ssid":"Office","channel":11,"passphrase":"correct horse"}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("POST: status %d %s", rec.Code, rec.Body)
	}
	if len(w.updates) != 1 || w.updates[0].SSID != "Office" || w.updates[0].Passphrase != "correct horse" {
		t.Fatalf("updates = %+v", w.updates)
	}
	w.err = errors.New("hostapd would not start")
	rec = post(t, h, "/api/wifi", `{"ssid":"Office"}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "hostapd would not start") {
		t.Fatalf("error: status %d %s", rec.Code, rec.Body)
	}
	if rec := post(t, h, "/api/wifi", `{"ssid":"Evil"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: status %d", rec.Code)
	}
	if len(w.updates) != 2 {
		t.Fatalf("updates = %d, want 2", len(w.updates))
	}
}

type fakeUpdater struct {
	calls []string
	err   error
}

func (f *fakeUpdater) Check(context.Context) error { f.calls = append(f.calls, "check"); return f.err }
func (f *fakeUpdater) Install(context.Context) error {
	f.calls = append(f.calls, "install")
	return f.err
}
func (f *fakeUpdater) Rollback(context.Context) error {
	f.calls = append(f.calls, "rollback")
	return f.err
}

func TestUpdateActions(t *testing.T) {
	u := &fakeUpdater{}
	h := NewHandler(state.NewStore(), Options{Updater: u})
	for _, name := range []string{"check", "install", "rollback"} {
		if rec := post(t, h, "/api/update/"+name, `{}`, nil); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d %s", name, rec.Code, rec.Body)
		}
	}
	if strings.Join(u.calls, ",") != "check,install,rollback" {
		t.Fatalf("calls = %v", u.calls)
	}
	u.err = errors.New("already up to date (v1.0.0)")
	rec := post(t, h, "/api/update/install", `{}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already up to date") {
		t.Fatalf("error: status %d %s", rec.Code, rec.Body)
	}
	// Another web page must not be able to install an update through the browser.
	u.calls = nil
	for _, path := range []string{"check", "install", "rollback"} {
		if rec := post(t, h, "/api/update/"+path, `{}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
			t.Fatalf("cross-site %s: status %d", path, rec.Code)
		}
	}
	if len(u.calls) != 0 {
		t.Fatalf("cross-site requests ran: %v", u.calls)
	}
	if rec := httptest.NewRecorder(); true {
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://172.16.0.1/api/update/install", nil))
		if rec.Code == http.StatusAccepted || len(u.calls) != 0 {
			t.Fatalf("a GET installed an update: %d %v", rec.Code, u.calls)
		}
	}
}

type fakeRules struct {
	enforce []bool
	restore int
	err     error
}

func (f *fakeRules) SetEnforce(_ context.Context, on bool) error {
	f.enforce = append(f.enforce, on)
	return f.err
}

func (f *fakeRules) Restore(context.Context) error { f.restore++; return f.err }

func TestRulesActions(t *testing.T) {
	r := &fakeRules{}
	h := NewHandler(state.NewStore(), Options{Rules: r})
	if rec := post(t, h, "/api/rules/enforce", `{"enabled":false}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if rec := post(t, h, "/api/rules/enforce", `{"enabled":true}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if len(r.enforce) != 2 || r.enforce[0] || !r.enforce[1] {
		t.Fatalf("enforce = %v", r.enforce)
	}
	if rec := post(t, h, "/api/rules/enforce", `{}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("missing field: status %d", rec.Code)
	}
	if rec := post(t, h, "/api/rules/restore", `{}`, nil); rec.Code != http.StatusAccepted || r.restore != 1 {
		t.Fatalf("restore: status %d, %d calls", rec.Code, r.restore)
	}
	r.err = errors.New("mini-net-man refused")
	if rec := post(t, h, "/api/rules/restore", `{}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("error: status %d", rec.Code)
	}
	if rec := post(t, h, "/api/rules/enforce", `{"enabled":false}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: status %d", rec.Code)
	}
}

type fakeSMS struct {
	msgs []state.SMS
	err  error
	n    int
}

func (f *fakeSMS) Inbox(context.Context) ([]state.SMS, error) {
	f.n++
	return f.msgs, f.err
}

func TestSMSIsReadOnlyWhenAsked(t *testing.T) {
	r := &fakeSMS{msgs: []state.SMS{{ID: 2, Sender: "VIP", Text: "urgent"}, {ID: 1, Sender: "Bank", Text: "hello"}}}
	h := NewHandler(state.NewStore(), Options{SMS: r})

	// Nothing reads the modem until the panel asks.
	if r.n != 0 {
		t.Fatalf("read %d times before anyone asked", r.n)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://172.16.0.1/api/sms", nil))
	if rec.Code != http.StatusOK || r.n != 1 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, %d reads, cache %q", rec.Code, r.n, rec.Header().Get("Cache-Control"))
	}
	var body struct {
		Messages []state.SMS `json:"messages"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &body); e != nil || len(body.Messages) != 2 || body.Messages[0].Text != "urgent" {
		t.Fatalf("body = %s, %v", rec.Body, e)
	}

	r.err = errors.New("cannot reach the modem")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://172.16.0.1/api/sms", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "cannot reach the modem") {
		t.Fatalf("error: status %d %s", rec.Code, rec.Body)
	}

	// Reading is a GET only; a POST must not reach the modem.
	n := r.n
	if rec := post(t, h, "/api/sms", `{}`, nil); rec.Code != http.StatusMethodNotAllowed || r.n != n {
		t.Fatalf("POST: status %d, %d reads", rec.Code, r.n-n)
	}
}

func TestFontIsServedFromTheOneEmbeddedCopy(t *testing.T) {
	h := NewHandler(state.NewStore(), Options{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://172.16.0.1/"+fonts.File, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/ttf" || rec.Body.Len() != len(fonts.UbuntuMono) || rec.Body.Len() == 0 {
		t.Fatalf("status %d, type %q, %d bytes (want %d)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len(), len(fonts.UbuntuMono))
	}
}
