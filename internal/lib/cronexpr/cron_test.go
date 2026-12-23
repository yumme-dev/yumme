package cronexpr

import (
	"strings"
	"testing"
	"time"
)

func mustParse(t *testing.T, expr string) Schedule {
	t.Helper()
	s, err := Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q) failed: %v", expr, err)
	}
	return s
}

func TestParseAcceptsValidExpressions(t *testing.T) {
	tests := []struct {
		expr   string
		minute uint64
		hour   uint64
		dom    uint64
		month  uint64
		dow    uint64
	}{
		{expr: "0 2 * * *", minute: 1 << 0, hour: 1 << 2, dom: domAll(), month: 0x1FFE, dow: 0x7F},
		{expr: "*/15 * * * *", minute: (1 << 0) | (1 << 15) | (1 << 30) | (1 << 45), hour: 0xFFFFFF, dom: domAll(), month: 0x1FFE, dow: 0x7F},
		{expr: "0,10,20,30,40,50 * * * *", minute: (1 << 0) | (1 << 10) | (1 << 20) | (1 << 30) | (1 << 40) | (1 << 50), hour: 0xFFFFFF, dom: domAll(), month: 0x1FFE, dow: 0x7F},
		// Extra whitespace between fields is tolerated.
		{expr: "  30   4  1-5 * * ", minute: 1 << 30, hour: 1 << 4, dom: (1 << 1) | (1 << 2) | (1 << 3) | (1 << 4) | (1 << 5), month: 0x1FFE, dow: 0x7F},
		// Day-of-week 7 is normalized to 0 (Sunday).
		{expr: "0 3 * * 7", minute: 1 << 0, hour: 1 << 3, dom: domAll(), month: 0x1FFE, dow: 1 << 0},
		{expr: "0 3 * * 0", minute: 1 << 0, hour: 1 << 3, dom: domAll(), month: 0x1FFE, dow: 1 << 0},
		{expr: "0 3 * * 5-7", minute: 1 << 0, hour: 1 << 3, dom: domAll(), month: 0x1FFE, dow: (1 << 5) | (1 << 6) | (1 << 0)},
		// Steps on ranges and stars.
		{expr: "0 9-17/2 * * *", minute: 1 << 0, hour: (1 << 9) | (1 << 11) | (1 << 13) | (1 << 15) | (1 << 17), dom: domAll(), month: 0x1FFE, dow: 0x7F},
		{expr: "0 0 */7 * *", minute: 1 << 0, hour: 1 << 0, dom: (1 << 1) | (1 << 8) | (1 << 15) | (1 << 22) | (1 << 29), month: 0x1FFE, dow: 0x7F},
		// Range with both endpoints equal is a single value.
		{expr: "0 0 15 6 *", minute: 1 << 0, hour: 1 << 0, dom: 1 << 15, month: 1 << 6, dow: 0x7F},
	}
	for _, tc := range tests {
		s := mustParse(t, tc.expr)
		if s.minute != tc.minute || s.hour != tc.hour || s.dom != tc.dom || s.month != tc.month || s.dow != tc.dow {
			t.Errorf("Parse(%q) = minute %b hour %b dom %b month %b dow %b, want minute %b hour %b dom %b month %b dow %b",
				tc.expr, s.minute, s.hour, s.dom, s.month, s.dow, tc.minute, tc.hour, tc.dom, tc.month, tc.dow)
		}
	}
}

func TestParseRejectsMalformedExpressions(t *testing.T) {
	tests := []struct {
		expr string
		why  string
	}{
		{"", "empty expression"},
		{"   ", "whitespace-only expression"},
		{"* * * *", "too few fields"},
		{"* * * * * *", "too many fields"},
		{"60 * * * *", "minute above 59"},
		{"* 24 * * *", "hour above 23"},
		{"* * 0 * *", "day-of-month below 1"},
		{"* * 32 * *", "day-of-month above 31"},
		{"* * * 0 *", "month below 1"},
		{"* * * 13 *", "month above 12"},
		{"* * * * 8", "day-of-week above 7"},
		{"*/0 * * * *", "zero step on star"},
		{"1-5/0 * * * *", "zero step on range"},
		{"5-2 * * * *", "inverted range"},
		{"5/2 * * * *", "step on a single value"},
		{"a * * * *", "non-numeric minute"},
		{"* * * * monday", "non-numeric day-of-week"},
		{"1,,2 * * * *", "empty element"},
		{"1- * * * *", "dangling range start"},
		{"-5 * * * *", "dangling range end"},
		{"1-2-3 * * * *", "malformed range"},
		{"*/a * * * *", "non-numeric step"},
		{"*/1.5 * * * *", "fractional step"},
		{"*/1/2 * * * *", "multiple steps"},
		{"+5 * * * *", "signed number"},
		{"0x10 * * * *", "hexadecimal number"},
	}
	for _, tc := range tests {
		if _, err := Parse(tc.expr); err == nil {
			t.Errorf("Parse(%q) (%s) succeeded, want error", tc.expr, tc.why)
		}
	}
}

func TestNextBasicSchedules(t *testing.T) {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) // Thursday.
	tests := []struct {
		expr  string
		after time.Time
		want  time.Time
	}{
		{expr: "0 2 * * *", after: ref, want: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)},
		// Strictly after: 02:00:00 itself must not match as the next firing.
		{expr: "0 2 * * *", after: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC), want: time.Date(2026, 1, 2, 2, 0, 0, 0, time.UTC)},
		// Sub-minute precision rounds up to the next whole minute first.
		{expr: "0 2 * * *", after: time.Date(2026, 1, 1, 2, 0, 30, int(500*time.Millisecond), time.UTC), want: time.Date(2026, 1, 2, 2, 0, 0, 0, time.UTC)},
		{expr: "0 */6 * * *", after: ref, want: time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)},
		{expr: "*/15 * * * *", after: ref, want: time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)},
		{expr: "*/15 * * * *", after: time.Date(2026, 1, 1, 0, 30, 31, 0, time.UTC), want: time.Date(2026, 1, 1, 0, 45, 0, 0, time.UTC)},
		{expr: "30 4 1-5 * *", after: ref, want: time.Date(2026, 1, 1, 4, 30, 0, 0, time.UTC)},
		// Day 6 is outside 1-5, so the next firing rolls to the next month.
		{expr: "30 4 1-5 * *", after: time.Date(2026, 1, 5, 4, 30, 0, 0, time.UTC), want: time.Date(2026, 2, 1, 4, 30, 0, 0, time.UTC)},
		// Sunday via 0.
		{expr: "0 3 * * 0", after: ref, want: time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC)},
		// Sunday via 7 must behave exactly like 0.
		{expr: "0 3 * * 7", after: ref, want: time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC)},
		// Year rollover.
		{expr: "0 0 1 1 *", after: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), want: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range tests {
		got := mustParse(t, tc.expr).Next(tc.after)
		if !got.Equal(tc.want) {
			t.Errorf("Next after %s for %q = %s, want %s", tc.after, tc.expr, got, tc.want)
		}
		if got.Location() != time.UTC {
			t.Errorf("Next after %s for %q returned non-UTC location %v", tc.after, tc.expr, got.Location())
		}
	}
}

// TestNextDomDowStandardSemantics checks the Vixie-cron rule: when both
// day-of-month and day-of-week are restricted, a day matches if EITHER field
// matches; when either field is *, BOTH must match.
func TestNextDomDowStandardSemantics(t *testing.T) {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) // Thursday.
	tests := []struct {
		expr string
		want time.Time
		note string
	}{
		// Both restricted: 13th OR Friday. Jan 2, 2026 is the first Friday.
		{expr: "0 0 13 * 5", want: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), note: "13th or Friday matches the earlier Friday"},
		// Only dom restricted: 13th of any month.
		{expr: "0 0 13 * *", want: time.Date(2026, 1, 13, 0, 0, 0, 0, time.UTC), note: "dom restricted alone requires the 13th"},
		// Only dow restricted: first Friday.
		{expr: "0 0 * * 5", want: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), note: "dow restricted alone requires Friday"},
	}
	for _, tc := range tests {
		got := mustParse(t, tc.expr).Next(ref)
		if !got.Equal(tc.want) {
			t.Errorf("%s: Next for %q = %s, want %s", tc.note, tc.expr, got, tc.want)
		}
	}
}

func TestNextLeapYearAndImpossibleDates(t *testing.T) {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Feb 29 exists only in leap years; the next one after 2026 is 2028.
	got := mustParse(t, "0 0 29 2 *").Next(ref)
	if want := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next for Feb 29 = %s, want %s", got, want)
	}

	// February never has 30 or 31 days: the search must give up after four
	// years and return the zero time.
	for _, expr := range []string{"0 0 30 2 *", "0 0 31 2 *"} {
		if got := mustParse(t, expr).Next(ref); !got.IsZero() {
			t.Errorf("Next for %q = %s, want the zero time", expr, got)
		}
	}

	// A schedule that never fires also reports fewer than 24 occurrences.
	if err := ValidateMinInterval("0 0 31 2 *", 15*time.Minute); err == nil {
		t.Error("ValidateMinInterval for a never-firing expression succeeded, want error")
	}
}

// TestNextConsecutiveOccurrences walks 24 consecutive firings of a few
// schedules and verifies every firing matches the parsed masks and that gaps
// behave as expected.
func TestNextConsecutiveOccurrences(t *testing.T) {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		expr      string
		wantGaps  []time.Duration
		wantCount int
	}{
		// 24 firings of */15 are all exactly 15 minutes apart.
		{expr: "*/15 * * * *", wantCount: 24, wantGaps: []time.Duration{15 * time.Minute}},
		// 0 */6 yields 4 firings per day, each 6 hours apart.
		{expr: "0 */6 * * *", wantCount: 24, wantGaps: []time.Duration{6 * time.Hour}},
		// 0 2 once daily: 24 hours apart.
		{expr: "0 2 * * *", wantCount: 24, wantGaps: []time.Duration{24 * time.Hour}},
		// 0,10 alternates 50-minute and 10-minute gaps within each hour.
		{expr: "0,10 * * * *", wantCount: 24, wantGaps: []time.Duration{50 * time.Minute, 10 * time.Minute}},
	}
	for _, tc := range tests {
		s := mustParse(t, tc.expr)
		prev := s.Next(ref)
		for i := 1; i < tc.wantCount; i++ {
			next := s.Next(prev)
			gap := next.Sub(prev)
			if gap <= 0 || gap > 24*time.Hour {
				t.Fatalf("%q: unexpected gap %s between %s and %s", tc.expr, gap, prev, next)
			}
			// Every firing must be an exact minute boundary in UTC.
			if next.Nanosecond() != 0 || next.Second() != 0 || next.Location() != time.UTC {
				t.Fatalf("%q: firing %s is not a whole UTC minute", tc.expr, next)
			}
			prev = next
		}
		// Verify the observed gap cycle matches the expected sequence.
		cur := mustParse(t, tc.expr).Next(ref)
		for i := 0; i < tc.wantCount-1; i++ {
			next := mustParse(t, tc.expr).Next(cur)
			gap := next.Sub(cur)
			want := tc.wantGaps[i%len(tc.wantGaps)]
			if gap != want {
				t.Errorf("%q: gap %d = %s, want %s", tc.expr, i, gap, want)
				break
			}
			cur = next
		}
	}
}

func TestValidateMinInterval(t *testing.T) {
	minInterval := 15 * time.Minute
	tests := []struct {
		expr    string
		wantErr bool
		why     string
	}{
		{expr: "*/15 * * * *", wantErr: false, why: "exactly the 15 minute minimum"},
		{expr: "0 2 * * *", wantErr: false, why: "daily is well above the minimum"},
		{expr: "0 */6 * * *", wantErr: false, why: "six-hour cadence is above the minimum"},
		{expr: "30 4 1-5 * *", wantErr: false, why: "day-of-month range daily"},
		{expr: "0 3 * * 0", wantErr: false, why: "weekly Sunday"},
		{expr: "0 3 * * 7", wantErr: false, why: "weekly Sunday via 7"},
		{expr: "0 * * * *", wantErr: false, why: "hourly"},
		{expr: "*/5 * * * *", wantErr: true, why: "five-minute cadence is too dense"},
		{expr: "0,10 * * * *", wantErr: true, why: "ten-minute gap inside the hour"},
		{expr: "0,45 * * * *", wantErr: false, why: "45-minute alternating gaps pass"},
		{expr: "* * * * *", wantErr: true, why: "every minute is too dense"},
		{expr: "* * 31 2 *", wantErr: true, why: "never-firing schedule"},
		{expr: "not a cron", wantErr: true, why: "malformed expression"},
	}
	for _, tc := range tests {
		err := ValidateMinInterval(tc.expr, minInterval)
		if tc.wantErr && err == nil {
			t.Errorf("ValidateMinInterval(%q) (%s) succeeded, want error", tc.expr, tc.why)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("ValidateMinInterval(%q) (%s) = %v, want success", tc.expr, tc.why, err)
		}
	}
}

func TestValidateMinIntervalErrorMentionsDetails(t *testing.T) {
	err := ValidateMinInterval("*/5 * * * *", 15*time.Minute)
	if err == nil {
		t.Fatal("ValidateMinInterval for */5 succeeded, want error")
	}
	for _, want := range []string{"*/5 * * * *", "5m0s", "15m0s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	if err := ValidateMinInterval("30 25 * * *", 15*time.Minute); err == nil {
		t.Error("ValidateMinInterval with an invalid expression succeeded, want the parse error")
	}
}
