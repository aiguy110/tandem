package cron

import (
	"testing"
	"time"
)

func TestNextIntervalAndCron(t *testing.T) {
	base := time.Date(2026, time.August, 2, 12, 3, 17, 0, time.UTC)
	got, err := Next("every 5m", "UTC", base)
	if err != nil || !got.Equal(base.Add(5*time.Minute)) {
		t.Fatalf("interval=%s err=%v", got, err)
	}
	got, err = Next("*/5 * * * *", "UTC", base)
	want := time.Date(2026, time.August, 2, 12, 5, 0, 0, time.UTC)
	if err != nil || !got.Equal(want) {
		t.Fatalf("cron=%s want=%s err=%v", got, want, err)
	}
}

func TestNextUsesTimezone(t *testing.T) {
	base := time.Date(2026, time.August, 2, 12, 0, 0, 0, time.UTC)
	got, err := Next("0 9 * * *", "America/New_York", base)
	if err != nil {
		t.Fatal(err)
	}
	if got.Hour() != 9 || got.Location().String() != "America/New_York" {
		t.Fatalf("got=%s (%s)", got, got.Location())
	}
}

func TestParseFieldRejectsInvalidRanges(t *testing.T) {
	if _, err := parseField("61", 0, 59); err == nil {
		t.Fatal("expected out-of-range error")
	}
	if _, err := parseField("*/0", 0, 59); err == nil {
		t.Fatal("expected invalid step error")
	}
}
