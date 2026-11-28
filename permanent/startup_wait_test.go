package main
import ("testing"; "time")
func TestChangedVoiceWaitCoversColdVoiceStartup(t *testing.T) { if changedVoiceWait < 180*time.Second { t.Fatal("cold Voice startup budget is shorter than its 180-second startup window") } }
