package main
import ("os"; "testing")
func TestLiveCaptureFaultRequiresExplicitOptIn(t *testing.T) {
 s:=fixture(t); s.role="old"
 if s.holdCaptureFault("capture-disabled") {t.Fatal("default must remain closed")}
 if e:=os.WriteFile(p(s.d,"LIVE_DEBUG"),[]byte("1\n"),0600);e!=nil {t.Fatal(e)}
 if !s.holdCaptureFault("capture-disabled") {t.Fatal("explicit live diagnosis must retain transport")}
 for _,k:=range []string{"health","acl-health","source-health","generation-or-session","voice-not-ready"} {if s.holdCaptureFault(k) {t.Fatal(k)}}
 s.role="right";if s.holdCaptureFault("capture-disabled") {t.Fatal("old only")}
}
