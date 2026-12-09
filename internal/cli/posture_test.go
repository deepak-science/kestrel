package cli

import (
	"errors"
	"slices"
	"testing"
)

func TestLoginOncePerProfile(t *testing.T) {
	var got []string
	p := Posture{Login: func(prof string) error { got = append(got, prof); return nil }}
	if err := p.login([]string{"a", "", "b", "a", "b"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("logins = %v, want [a b]", got)
	}
}

func TestLoginStopsAtFirstError(t *testing.T) {
	calls := 0
	p := Posture{Login: func(string) error { calls++; return errors.New("no session") }}
	if err := p.login([]string{"a", "b"}); err == nil {
		t.Fatal("want an error")
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

func TestAmbientPosture(t *testing.T) {
	ci := Posture{Binary: KestCI}
	if !ci.CI() || !ci.Ambient() {
		t.Error("kestci posture should be CI and ambient")
	}
	if err := ci.login([]string{"a"}); err != nil {
		t.Errorf("ambient login: %v", err)
	}
	kest := Posture{Binary: Kest, Login: func(string) error { return nil }}
	if kest.CI() || kest.Ambient() {
		t.Error("kest posture should be neither CI nor ambient")
	}
}
