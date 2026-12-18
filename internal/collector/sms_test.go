package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	dwr910m "github.com/alirezasn3/dlink-dwr-910m-api"
)

type fakeModem struct {
	mu       sync.Mutex
	msgs     []dwr910m.Message
	pageSize int
}

func (f *fakeModem) set(msgs ...dwr910m.Message) {
	f.mu.Lock()
	f.msgs = msgs
	f.mu.Unlock()
}

func (f *fakeModem) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	page, _ := strconv.Atoi(r.URL.Query().Get("pageIndex"))
	pages := (len(f.msgs) + f.pageSize - 1) / f.pageSize
	start := min((page-1)*f.pageSize, len(f.msgs))
	end := min(start+f.pageSize, len(f.msgs))
	_ = json.NewEncoder(w).Encode(dwr910m.Messages{CurrentPage: int64(page), TotalPages: int64(pages), TotalRecords: int64(len(f.msgs)), Messages: f.msgs[start:end]})
}

func sms(id int64, sender, date, text string) dwr910m.Message {
	return dwr910m.Message{ID: id, Sender: sender, Date: date, Content: text}
}

func newReader(srv *httptest.Server) *SMSReader {
	return &SMSReader{modem: dwr910m.New(srv.URL, 2*time.Second)}
}

func TestInboxIsNewestFirstAndListsEachMessageOnce(t *testing.T) {
	fake := &fakeModem{pageSize: 10}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	fake.set(
		sms(1, "Irancell", "25/09/2026 09:00", "old"),
		sms(2, "VIP", "25/09/2026 11:00", "urgent"),
		sms(3, "VIP", "25/09/2026 11:00", "urgent"), // the modem listed it twice
		sms(4, "Bank", "25/09/2026 10:00", "middle"),
	)
	got, e := newReader(srv).Inbox(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	var texts []string
	for _, m := range got {
		texts = append(texts, m.Text)
	}
	if want := []string{"urgent", "middle", "old"}; !slices.Equal(texts, want) {
		t.Fatalf("messages = %v, want %v", texts, want)
	}
	if got[0].Sender != "VIP" || got[0].Time.IsZero() {
		t.Fatalf("first = %+v", got[0])
	}
}

func TestInboxReadsEveryPageButKeepsOnlyTheNewest(t *testing.T) {
	fake := &fakeModem{pageSize: 10}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	var msgs []dwr910m.Message
	for i := range smsLimit + 20 {
		msgs = append(msgs, sms(int64(i+1), "Irancell", fmt.Sprintf("25/09/2026 10:%02d", i%60), fmt.Sprintf("message %d", i)))
	}
	fake.set(append(msgs, sms(999, "VIP", "25/09/2026 11:00", "urgent"))...)
	got, e := newReader(srv).Inbox(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if len(got) != smsLimit || got[0].Text != "urgent" {
		t.Fatalf("len = %d, first = %+v", len(got), got[0])
	}
}

func TestInboxOrdersByIDWhenTheModemsDatesCannotBeRead(t *testing.T) {
	fake := &fakeModem{pageSize: 10}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	fake.set(sms(1, "A", "someday", "first"), sms(3, "A", "later", "third"), sms(2, "A", "sometime", "second"))
	got, e := newReader(srv).Inbox(context.Background())
	if e != nil || len(got) != 3 || got[0].Text != "third" || got[2].Text != "first" || !got[0].Time.IsZero() {
		t.Fatalf("got %+v, %v", got, e)
	}
}

func TestEmptyInboxIsAnEmptyList(t *testing.T) {
	fake := &fakeModem{pageSize: 10}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	got, e := newReader(srv).Inbox(context.Background())
	if e != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v (a nil list would be sent as null)", got, e)
	}
}

func TestInboxReportsAModemThatIsNotThere(t *testing.T) {
	srv := httptest.NewServer(&fakeModem{pageSize: 10})
	r := newReader(srv)
	srv.Close()
	if _, e := r.Inbox(context.Background()); e == nil || !strings.Contains(e.Error(), "cannot reach the modem") {
		t.Fatalf("error = %v", e)
	}
}

func TestCleanModemText(t *testing.T) {
	for in, want := range map[string]string{
		"LTE":                   "LTE",
		"  LTE\n\t":             "LTE",
		"-71\t dBm":             "-71 dBm",
		"-71&nbsp;dBm":          "-71 dBm",
		"3 days\n    04:12:55 ": "3 days 04:12:55",
		" ":                     "",
	} {
		if got := cleanModemText(in); got != want {
			t.Errorf("cleanModemText(%q) = %q, want %q", in, got, want)
		}
	}
}
