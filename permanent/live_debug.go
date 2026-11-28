package main

// Explicit owner-requested diagnostic hold, not a claim of working capture.
// Integrity, process and resource failures are never suppressed.
func (s *service) holdCaptureFault(label string) bool {
 return s.role == "old" && label == "capture-disabled" && text(p(s.d,"LIVE_DEBUG")) == "1"
}
