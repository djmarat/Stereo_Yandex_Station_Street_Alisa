package main

import (
	"errors"
	"reflect"
	"testing"
)

type fake struct {
	calls []string
	fail  string
}

func (f *fake) Do(s string) error {
	f.calls = append(f.calls, s)
	if f.fail == s {
		return errors.New(s)
	}
	return nil
}
func TestFirstStartOrder(t *testing.T) {
	f := new(fake)
	if err := startup("old", f); err != nil {
		t.Fatal(err)
	}
	want := []string{"voice", "prepare", "server", "bridge", "peer", "takeover", "changed-voice", "client", "ready"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatal(f.calls)
	}
}
func TestMissingPeerNeverMutes(t *testing.T) {
	f := &fake{fail: "peer"}
	if startup("old", f) == nil || f.calls[len(f.calls)-1] != "peer" {
		t.Fatal(f.calls)
	}
}
func TestRightDoesNotChangeVoice(t *testing.T) {
	f := new(fake)
	if err := startup("right", f); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"voice", "prepare", "client", "ready"}) {
		t.Fatal(f.calls)
	}
}
