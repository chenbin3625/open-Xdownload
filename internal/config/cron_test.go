package config

import (
	"testing"
	"time"
)

func TestCronSpringForward(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2027, 3, 14, 1, 0, 0, 0, loc)
	for expr, want := range map[string]time.Time{
		"0 3 * * *": time.Date(2027, 3, 14, 3, 0, 0, 0, loc),
		"0 2 * * *": time.Date(2027, 3, 15, 2, 0, 0, 0, loc),
	} {
		got, err := NextCronRun(expr, loc.String(), from)
		if err != nil || !got.Equal(want) {
			t.Fatalf("%s got %v, %v, want %v", expr, got, err, want)
		}
	}
}

func TestCronScheduleNext(t *testing.T) {
	base := time.Date(2026, 11, 24, 2, 15, 0, 0, time.UTC)
	next, err := NextCronRun("0 3 * * *", "UTC", base)
	if err != nil {
		t.Fatalf("NextCronRun: %v", err)
	}
	want := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("got %v, want %v", next, want)
	}

	nextStep, err := NextCronRun("*/15 * * * *", "UTC", base)
	if err != nil {
		t.Fatalf("step cron: %v", err)
	}
	wantStep := time.Date(2026, 11, 24, 2, 30, 0, 0, time.UTC)
	if !nextStep.Equal(wantStep) {
		t.Fatalf("got %v, want %v", nextStep, wantStep)
	}

	nextMacro, err := NextCronRun("@daily", "Asia/Shanghai", time.Date(2026, 11, 24, 15, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("macro cron: %v", err)
	}
	// Asia/Shanghai midnight = 16:00 UTC
	wantMacro := time.Date(2026, 11, 24, 16, 0, 0, 0, time.UTC)
	if !nextMacro.Equal(wantMacro) {
		t.Fatalf("got %v, want %v", nextMacro, wantMacro)
	}

	if err := ValidateCron("bad cron", "UTC"); err == nil {
		t.Fatal("expected invalid cron error")
	}
	if err := ValidateCron("0 3 * * *", "Invalid/Zone"); err == nil {
		t.Fatal("expected invalid timezone error")
	}
	if err := ValidateCron("0 0 31 2 *", "UTC"); err == nil {
		t.Fatal("expected unsatisfiable cron 0 0 31 2 * to fail")
	}
	if err := ValidateCron("0 0 30 2 *", "UTC"); err == nil {
		t.Fatal("expected unsatisfiable cron 0 0 30 2 * to fail")
	}
	if err := ValidateCron("0 0 31 4 *", "UTC"); err == nil {
		t.Fatal("expected unsatisfiable cron 0 0 31 4 * to fail")
	}
	if err := ValidateCron("0 0 29 2 *", "UTC"); err != nil {
		t.Fatalf("Feb 29 cron should be satisfiable: %v", err)
	}
	if err := ValidateCron("0 0 31 2 1", "UTC"); err != nil {
		t.Fatalf("dom OR dow cron should be satisfiable: %v", err)
	}
	// wrapSunday 7/2 should match Sun, Tue, Thu, Sat (0, 2, 4, 6).
	sched, err := ParseCron("0 0 * * 7/2")
	if err != nil {
		t.Fatalf("ParseCron 7/2 failed: %v", err)
	}
	for day, want := range [7]bool{true, false, true, false, true, false, true} {
		if sched.weekdays[day] != want {
			t.Fatalf("7/2 weekday[%d] = %v, want %v", day, sched.weekdays[day], want)
		}
	}
}
