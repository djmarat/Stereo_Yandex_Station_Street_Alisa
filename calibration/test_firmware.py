import unittest
import street_live as live

class Firmware(unittest.TestCase):
    def test_zero_format_probe_does_not_claim_room_silence(self):
        import numpy as np
        got = live.format_probe_metrics(np.full(9600, 0.01))
        self.assertAlmostEqual(got['observed_rms'], 0.01)
        for bad in (np.array([]), np.array([float('nan')]), np.ones(9600)):
            with self.assertRaises(live.CalError):
                live.format_probe_metrics(bad)

    def test_transient_retries_entire_pair_without_relaxing_meter(self):
        import io
        from types import SimpleNamespace
        from unittest.mock import patch
        class Dry(live.Session):
            def __init__(self):
                super().__init__(io.StringIO())
                self.calls = 0
                self.snapshots = {s: SimpleNamespace(mixer=SimpleNamespace(raw=(179,))) for s in live.SPEAKERS}
                self.expected_mixers = dict.fromkeys(live.SPEAKERS, 'same')
            def volume(self, *args): pass
            def note(self, *args, **kwargs): pass
            def capture_one(self, *args):
                self.calls += 1
                if self.calls == 2:
                    raise live.CalError('post-latency level variation: test transient')
                return self.calls
        session = Dry()
        with patch('street_live.time.sleep'):
            rows = session.sweep((1.0, 1.0))
        self.assertEqual(len(rows), 15)
        self.assertEqual(session.calls, 32)
        self.assertEqual((rows[0].left, rows[0].right), (3, 4))

    def test_real_amp_readback(self):
        text = "Simple mixer control 'Master',0\nLimits: Playback 0 - 255\nMono: Playback 179 [70%]\nSimple mixer control 'Bluetooth Master',0\nMono: Playback 255 [100%] [0.00dB]\n"
        for side in ('L', 'R'):
            text += f"Simple mixer control 'speaker Acm8625 AMP Ch{side}',0\n  Capabilities: volume volume-joined\n  Playback channels: Mono\n  Capture channels: Mono\n  Limits: 0 - 511\n  Mono: 366 [72%] [-11.50dB]\n"
        self.assertEqual(live.mixer_read(text).amps, ((366, -11.5), (366, -11.5)))
        at_40 = text.replace('366 [72%] [-11.50dB]', '300 [59%] [-28.00dB]')
        self.assertEqual(live.mixer_read(at_40).amps, ((300, -28.0), (300, -28.0)))

    def test_playback_prebuffers_only_synthetic_source_in_tmpfs(self):
        cmd = live.playback_command(live.LEFT)
        self.assertIn('tmpfs', cmd)
        self.assertIn('/run/street-cal-', cmd)
        self.assertIn('source.raw', cmd)
        self.assertLess(cmd.index('dd of='), cmd.index('/usr/bin/aplay'))
        self.assertIn('wc -c', cmd)

    def test_timer_does_not_require_missing_applet(self):
        self.assertNotIn('busybox timeout', live.playback_command(live.LEFT))
        self.assertIn('/proc/', live.playback_command(live.LEFT))
