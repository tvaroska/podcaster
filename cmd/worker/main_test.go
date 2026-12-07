package main

import "testing"

func TestParseTaskAttempt(t *testing.T) {
	attempt, managed, err := parseTaskAttempt("")
	if err != nil || attempt != 0 || managed {
		t.Fatalf("empty: got (%d, %v, %v), want (0, false, nil)", attempt, managed, err)
	}
	attempt, managed, err = parseTaskAttempt("0")
	if err != nil || attempt != 0 || !managed {
		t.Fatalf("zero: got (%d, %v, %v), want (0, true, nil)", attempt, managed, err)
	}
	attempt, managed, err = parseTaskAttempt(" 2 ")
	if err != nil || attempt != 2 || !managed {
		t.Fatalf("two: got (%d, %v, %v), want (2, true, nil)", attempt, managed, err)
	}
	for _, bad := range []string{"-1", "abc"} {
		if _, _, err := parseTaskAttempt(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}
