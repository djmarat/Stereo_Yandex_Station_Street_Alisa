package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestInitialAndAggregateTransitions(t *testing.T) {
	for _, c := range []struct {
		counts []int
		want   []bool
	}{
		{[]int{0, 0, 1, 1, 2, 1, 0, 0, 1}, []bool{false, true, false, true}},
		{[]int{2, 1, 0}, []bool{true, false}},
	} {
		var p policy
		var got []bool
		for _, n := range c.counts {
			p.observe(n, func(mute bool) error { got = append(got, mute); return nil })
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("actions = %v; want %v", got, c.want)
		}
	}
}

func TestHelperFailureRetriesOnlyOnFreshValidSnapshot(t *testing.T) {
	var p policy
	var got []bool
	act := func(mute bool) error {
		got = append(got, mute)
		if len(got) == 2 {
			return errors.New("synthetic failure")
		}
		return nil
	}
	for _, n := range []int{-1, 1, 0, -1, -1, 0, 0, -1, 1, -1, 1} {
		_ = p.observe(n, act)
	}
	if want := []bool{true, false, false, true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("actions = %v, want %v", got, want)
	}
}

func TestFailedTransitionInvalidatesPriorAppliedState(t *testing.T) {
	var p policy
	var got []bool
	act := func(mute bool) error {
		got = append(got, mute)
		if len(got) == 2 {
			return errors.New("possibly partly applied")
		}
		return nil
	}
	for _, n := range []int{1, 0, -1, 1} {
		_ = p.observe(n, act)
	}
	if want := []bool{true, false, true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("actions = %v, want %v", got, want)
	}
}
