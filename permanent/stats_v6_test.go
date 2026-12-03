package main

import "testing"

func TestV6AttemptGenerationIsNotContinuityLoss(t *testing.T) {
	var a, b stats
	b[4], b[50] = 1, 1
	a[35] = 1 // pcm_tee.c T_ATTEMPT_GEN
	if e := generation(a, b); e != nil {
		t.Fatal(e)
	}
	a[36] = 1 // pcm_tee.c T_CONTINUITY_LOST
	if generation(a, b) == nil {
		t.Fatal("ignored continuity loss")
	}
}
