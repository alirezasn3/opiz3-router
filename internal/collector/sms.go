package collector

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	dwr910m "github.com/alirezasn3/dlink-dwr-910m-api"
	"opiz3-router/internal/config"
	"opiz3-router/internal/state"
)

const (
	smsLimit    = 50
	smsMaxPages = 30
)

// SMSReader reads the modem's inbox when asked. Nothing is polled or kept: the
// panel loads the messages when someone opens them, so the modem is left alone
// the rest of the time.
type SMSReader struct {
	mu    sync.Mutex
	modem *dwr910m.DWR910M
}

func NewSMSReader(cfg config.Config) *SMSReader {
	return &SMSReader{modem: dwr910m.New("http://"+cfg.Modem.Address, 5*time.Second)}
}

var modemDateLayouts = []string{
	"2006-01-02 15:04:05",
	"2006/01/02 15:04:05",
	"2006-01-02T15:04:05",
	"02/01/2006 15:04:05",
	"2006-01-02 15:04",
	"02/01/2006 15:04",
}

func parseModemDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range modemDateLayouts {
		if t, e := time.ParseInLocation(layout, s, time.Local); e == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func smsKey(m dwr910m.Message) string {
	return m.Sender + "\x00" + m.Date + "\x00" + m.Content
}

// Inbox returns the messages in the modem's inbox, newest first, at most
// smsLimit of them. A message listed twice is listed once.
func (r *SMSReader) Inbox(ctx context.Context) ([]state.SMS, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	msgs, e := readInbox(ctx, r.modem)
	if e != nil {
		return nil, e
	}
	listed := map[string]bool{}
	inbox := []state.SMS{}
	for _, m := range msgs {
		key := smsKey(m)
		if listed[key] {
			continue
		}
		listed[key] = true
		t, _ := parseModemDate(m.Date)
		inbox = append(inbox, state.SMS{ID: m.ID, Sender: m.Sender, Time: t, Text: m.Content})
	}
	slices.SortStableFunc(inbox, func(a, b state.SMS) int {
		return cmp.Or(b.Time.Compare(a.Time), cmp.Compare(b.ID, a.ID))
	})
	if len(inbox) > smsLimit {
		inbox = inbox[:smsLimit]
	}
	return inbox, nil
}

func readInbox(ctx context.Context, modem *dwr910m.DWR910M) ([]dwr910m.Message, error) {
	var all []dwr910m.Message
	for page := 1; page <= smsMaxPages; page++ {
		req, e := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/PageList?pageIndex=%d", modem.Address, page), nil)
		if e != nil {
			return nil, e
		}
		res, e := modem.C.Do(req)
		if e != nil {
			return nil, fmt.Errorf("cannot reach the modem: %w", e)
		}
		var p dwr910m.Messages
		e = json.NewDecoder(res.Body).Decode(&p)
		res.Body.Close()
		if e != nil {
			return nil, fmt.Errorf("inbox page %d: %w", page, e)
		}
		all = append(all, p.Messages...)
		if len(p.Messages) == 0 || int64(page) >= p.TotalPages {
			break
		}
	}
	return all, nil
}
