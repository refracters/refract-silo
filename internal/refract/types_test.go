package refract

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCalendarFactInstant(t *testing.T) {
	paris := "Europe/Paris"
	cases := []struct {
		fact CalendarFact
		want string
	}{
		{CalendarFact{Local: "2026-10-27T21:40:00.000000+01:00", TZ: &paris}, "2026-10-27T20:40:00Z"},
		{CalendarFact{Local: "2026-07-01T21:40:00", TZ: &paris}, "2026-07-01T19:40:00Z"},
		{CalendarFact{Local: "2026-10-26", TZ: &paris}, "2026-10-26T11:00:00Z"},
		{CalendarFact{Local: "2026-10-26"}, "2026-10-26T12:00:00Z"},
	}
	for _, c := range cases {
		got, ok := c.fact.Instant()
		if !ok || got.Format(time.RFC3339) != c.want {
			t.Errorf("%+v: got %v %v, want %s", c.fact, got, ok, c.want)
		}
	}
	if _, ok := (&CalendarFact{Local: "yesterday"}).Instant(); ok {
		t.Error("a malformed date was read")
	}
	var missing *CalendarFact
	if _, ok := missing.Instant(); ok {
		t.Error("a null date was read")
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	header := map[string][]string{"Retry-After": {"42"}}
	if got := RetryAfter(header, now); got != 42*time.Second {
		t.Fatalf("seconds: %v", got)
	}
	header["Retry-After"] = []string{now.Add(time.Minute).Format(http.TimeFormat)}
	if got := RetryAfter(header, now); got != time.Minute {
		t.Fatalf("date: %v", got)
	}
}

func TestLimiterObservesTheRateLimitHeader(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var slept []time.Duration
	limiter := NewLimiter(120, 2, func() time.Time { return now }, func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	})
	limiter.Observe(map[string][]string{"Ratelimit": {`"api-v1";r=0;t=7`}})
	if err := limiter.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(slept) == 0 || slept[0] != 7*time.Second {
		t.Fatalf("slept %v, want the window's 7 s first", slept)
	}
}
