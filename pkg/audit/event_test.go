package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
	"prohibitorum/pkg/textclean"
)

type captureQ struct {
	db.Querier
	got    db.InsertCredentialEventParams
	called bool
	err    error
}

func (c *captureQ) InsertCredentialEvent(_ context.Context, p db.InsertCredentialEventParams) error {
	c.called = true
	c.got = p
	return c.err
}

func ptrInt32(v int32) *int32 { return &v }
func ptrInt64(v int64) *int64 { return &v }
func ptrAddr(s string) *netip.Addr {
	a := netip.MustParseAddr(s)
	return &a
}

func TestWriter_RecordMarshalsDetail(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	credRef := int64(7)
	err := w.Record(context.Background(), Record{
		AccountID:     ptrInt32(42),
		Factor:        FactorPassword,
		Event:         EventUse,
		CredentialRef: &credRef,
		IP:            ptrAddr("203.0.113.7"),
		UserAgent:     "test/1",
		Detail:        map[string]any{"reason": "ok"},
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if !cap.called {
		t.Fatal("InsertCredentialEvent was not called")
	}

	if cap.got.AccountID == nil || *cap.got.AccountID != 42 {
		t.Errorf("AccountID = %v, want *42", cap.got.AccountID)
	}
	if cap.got.Factor != string(FactorPassword) {
		t.Errorf("Factor = %q, want %q", cap.got.Factor, FactorPassword)
	}
	if cap.got.Event != EventUse {
		t.Errorf("Event = %q, want %q", cap.got.Event, EventUse)
	}
	if !cap.got.CredentialRef.Valid || cap.got.CredentialRef.Int64 != 7 {
		t.Errorf("CredentialRef = %+v, want {Int64: 7, Valid: true}", cap.got.CredentialRef)
	}
	if cap.got.Ip == nil || cap.got.Ip.String() != "203.0.113.7" {
		t.Errorf("Ip = %v, want 203.0.113.7", cap.got.Ip)
	}
	if !cap.got.UserAgent.Valid || cap.got.UserAgent.String != "test/1" {
		t.Errorf("UserAgent = %+v, want {String: test/1, Valid: true}", cap.got.UserAgent)
	}

	var decoded map[string]any
	if err := json.Unmarshal(cap.got.Detail, &decoded); err != nil {
		t.Fatalf("Detail not valid JSON: %v (raw: %q)", err, cap.got.Detail)
	}
	if decoded["reason"] != "ok" {
		t.Errorf("Detail.reason = %v, want ok", decoded["reason"])
	}
}

func TestWriter_RecordNilAccountWritesNull(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		Factor: FactorPassword,
		Event:  EventFail,
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if cap.got.AccountID != nil {
		t.Errorf("AccountID = %v, want nil (SQL NULL)", *cap.got.AccountID)
	}
}

func TestWriter_RecordNilCredentialRefWritesNull(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		AccountID: ptrInt32(1),
		Factor:    FactorPassword,
		Event:     EventUse,
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if cap.got.CredentialRef.Valid {
		t.Errorf("CredentialRef.Valid = true, want false (SQL NULL)")
	}
}

func TestWriter_RecordNilDetailWritesNull(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		AccountID: ptrInt32(1),
		Factor:    FactorPassword,
		Event:     EventUse,
		Detail:    nil,
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if cap.got.Detail != nil {
		t.Errorf("Detail = %q, want nil byte slice (got literal JSON null would be a bug)", cap.got.Detail)
	}
}

func TestWriter_RecordNilIPLeavesIPNil(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		AccountID: ptrInt32(1),
		Factor:    FactorPassword,
		Event:     EventUse,
		IP:        nil,
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if cap.got.Ip != nil {
		t.Errorf("Ip = %v, want nil (SQL NULL)", cap.got.Ip)
	}
}

func TestWriter_RecordEmptyUserAgentWritesNull(t *testing.T) {
	cap := &captureQ{}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		AccountID: ptrInt32(1),
		Factor:    FactorPassword,
		Event:     EventUse,
		UserAgent: "",
	})
	if err != nil {
		t.Fatalf("Record returned error: %v", err)
	}
	if cap.got.UserAgent.Valid {
		t.Errorf("UserAgent = %+v, want {Valid: false} (SQL NULL)", cap.got.UserAgent)
	}
}

func TestWriter_RecordPropagatesError(t *testing.T) {
	sentinel := errors.New("simulated PG failure")
	cap := &captureQ{err: sentinel}
	w := NewWriter(cap)

	err := w.Record(context.Background(), Record{
		AccountID: ptrInt32(1),
		Factor:    FactorPassword,
		Event:     EventUse,
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("Record err = %v, want wrapping %v", err, sentinel)
	}
}

// Defensive: confirm pgtype.Int8 zero value is invalid, matching SQL NULL semantics.
func TestWriter_PgtypeInt8ZeroIsNull(t *testing.T) {
	var z pgtype.Int8
	if z.Valid {
		t.Fatal("pgtype.Int8 zero value unexpectedly Valid; test assumptions broken")
	}
}

func TestWriter_RecordAddsPATID(t *testing.T) {
	ctx := WithPATActor(context.Background(), 12)
	for name, detail := range map[string]map[string]any{
		"nil detail":   nil,
		"other detail": {"reason": "ok"},
	} {
		cap := &captureQ{}
		if err := NewWriter(cap).Record(ctx, Record{Factor: FactorPassword, Event: EventUse, Detail: detail}); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(cap.got.Detail, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got["pat_id"] != float64(12) {
			t.Errorf("%s: pat_id = %v", name, got["pat_id"])
		}
		if detail != nil {
			if _, mutated := detail["pat_id"]; mutated {
				t.Errorf("%s: caller's map was mutated", name)
			}
		}
	}

	cap := &captureQ{}
	if err := NewWriter(cap).Record(ctx, Record{Factor: FactorPassword, Event: EventUse, Detail: map[string]any{"pat_id": 99}}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(cap.got.Detail, &got)
	if got["pat_id"] != float64(99) {
		t.Errorf("explicit pat_id overwritten: %v", got["pat_id"])
	}

	cap = &captureQ{}
	_ = NewWriter(cap).Record(context.Background(), Record{Factor: FactorPassword, Event: EventUse})
	if cap.got.Detail != nil {
		t.Errorf("no PAT actor should leave Detail alone, got %s", cap.got.Detail)
	}
}

// Request text is stored as valid UTF-8 of bounded size: PostgreSQL refuses an
// invalid byte in a text column and a NUL escape in jsonb, and either used to
// drop the whole row.
func TestWriter_RecordCleansRequestText(t *testing.T) {
	cap := &captureQ{}
	ctx := WithRequestMeta(context.Background(), "203.0.113.7", "Mozilla\xff"+strings.Repeat("<", 1<<20))
	callerDetail := map[string]any{
		"upstream_code": "denied\x00" + strings.Repeat("x", 4096),
		"nested":        map[string]any{"name": "bad\xfe"},
		"scopes":        []string{"openid\x00"},
		"count":         3,
	}
	if err := NewWriter(cap).Record(ctx, Record{Factor: FactorSession, Event: EventFail, Detail: callerDetail}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	ua := cap.got.UserAgent.String
	if !utf8.ValidString(ua) || len(ua) > textclean.MaxUserAgent || !strings.HasPrefix(ua, "Mozilla�") {
		t.Fatalf("UserAgent = %q (%d bytes), want valid UTF-8 cut to %d bytes", ua[:min(len(ua), 32)], len(ua), textclean.MaxUserAgent)
	}
	if bytes.Contains(cap.got.Detail, []byte(`\u0000`)) || !utf8.Valid(cap.got.Detail) {
		t.Fatalf("Detail still carries NUL or invalid UTF-8: %q", cap.got.Detail[:64])
	}
	var decoded struct {
		UpstreamCode string            `json:"upstream_code"`
		Nested       map[string]string `json:"nested"`
		Scopes       []string          `json:"scopes"`
		Count        int               `json:"count"`
	}
	if err := json.Unmarshal(cap.got.Detail, &decoded); err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if len(decoded.UpstreamCode) != maxDetailString || decoded.Nested["name"] != "bad�" || decoded.Scopes[0] != "openid" || decoded.Count != 3 {
		t.Fatalf("Detail = %+v", decoded)
	}
	if len(callerDetail["upstream_code"].(string)) != 4096+7 {
		t.Fatal("Record changed the caller's Detail map")
	}
}
