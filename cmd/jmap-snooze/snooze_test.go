package main

import (
	"testing"
	"time"
)

func TestDueKeywordRoundTrip(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// 10:00 in Berlin in December is 09:00 UTC: the keyword is always UTC.
	due := time.Date(2026, 12, 20, 10, 0, 0, 0, berlin)
	k := dueKeyword("snooze-", due)
	if k != "snooze-20261220t0900" {
		t.Fatalf("dueKeyword = %q", k)
	}
	got, ok := parseDueKeyword("snooze-", k)
	if !ok || !got.Equal(due) {
		t.Errorf("parse(%q) = %v, %v; want %v", k, got, ok, due)
	}
	// The prefix may be written in any case, the keyword is lower case.
	if k := dueKeyword("Snooze-", due); k != "snooze-20261220t0900" {
		t.Errorf("dueKeyword with a capital prefix = %q", k)
	}
}

func TestParseDueKeyword(t *testing.T) {
	cases := []struct {
		name, keyword string
		want          time.Time
		ok            bool
	}{
		{"valid", "snooze-20261220t0900", time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), true},
		{"upper case, as a server may return it", "SNOOZE-20261220T0900", time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), true},
		{"midnight", "snooze-20270101t0000", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), true},
		{"last minute of the day", "snooze-20261231t2359", time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC), true},
		{"another prefix", "wv-20261220t0900", time.Time{}, false},
		{"a system keyword", "$seen", time.Time{}, false},
		{"no time", "snooze-", time.Time{}, false},
		{"too short", "snooze-20261220t090", time.Time{}, false},
		{"too long", "snooze-20261220t09000", time.Time{}, false},
		{"no t", "snooze-20261220x0900", time.Time{}, false},
		{"letters instead of digits", "snooze-2026122at0900", time.Time{}, false},
		{"month 13", "snooze-20261320t0900", time.Time{}, false},
		{"day 32", "snooze-20261232t0900", time.Time{}, false},
		{"hour 24", "snooze-20261220t2400", time.Time{}, false},
		{"minute 60", "snooze-20261220t0960", time.Time{}, false},
		{"a sign in the digits", "snooze-2026-220t0900", time.Time{}, false},
	}
	for _, c := range cases {
		got, ok := parseDueKeyword("snooze-", c.keyword)
		if ok != c.ok || (ok && !got.Equal(c.want)) {
			t.Errorf("%s: parse(%q) = %v, %v; want %v, %v", c.name, c.keyword, got, ok, c.want, c.ok)
		}
	}
}

func TestDateFolderDue(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		hour int
		want time.Time // in UTC
		ok   bool
	}{
		// Winter time, UTC+1: 08:00 in Berlin is 07:00 UTC.
		{"2026-12-20", 8, time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC), true},
		// Summer time, UTC+2: 08:00 in Berlin is 06:00 UTC.
		{"2027-07-01", 8, time.Date(2027, 7, 1, 6, 0, 0, 0, time.UTC), true},
		{"2026-12-20", 0, time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC), true},
		{"2026-13-01", 8, time.Time{}, false},
		{"2026-02-30", 8, time.Time{}, false},
		{"2026-1-1", 8, time.Time{}, false},
		{"20261220", 8, time.Time{}, false},
		{"Monday", 8, time.Time{}, false},
		{"2026-12-20 ", 8, time.Time{}, false},
	}
	for _, c := range cases {
		got, ok := dateFolderDue(c.name, berlin, c.hour)
		if ok != c.ok || (ok && !got.Equal(c.want)) {
			t.Errorf("dateFolderDue(%q, %d) = %v, %v; want %v, %v", c.name, c.hour, got.UTC(), ok, c.want, c.ok)
		}
	}
}
