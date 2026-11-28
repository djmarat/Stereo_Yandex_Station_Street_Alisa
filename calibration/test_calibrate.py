import unittest
from contextlib import redirect_stdout, redirect_stderr
from io import StringIO
from unittest.mock import patch

import numpy as np

import calibrate as c


class MeterTests(unittest.TestCase):
    def scene(self, gain=0.2, noise=0.00015):
        rng = np.random.default_rng(8)
        x = rng.normal(0, noise, c.RATE * 7)
        start = c.RATE + 3187
        stimulus = c.tone()
        x[start:start + len(stimulus)] += gain * stimulus
        return x

    def test_recovers_gain_with_noise_and_variable_latency(self):
        one = c.measure_capture(self.scene(0.2))
        two = c.measure_capture(self.scene(0.25))
        self.assertAlmostEqual(two.corrected_rms / one.corrected_rms, 1.25, places=3)
        self.assertGreater(one.snr_db, 30)
        self.assertGreater(one.frame_count, 0)

    def test_steady_power_is_independent_of_ssh_phase(self):
        amp = 0.21
        stimulus = c.tone() * amp
        measured = []
        for offset in (52001, 52538, 54635, 55001):
            x = np.zeros(c.RATE*6)
            x[offset:offset+len(stimulus)] = stimulus
            measured.append(c.measure_capture(x).corrected_rms)
        np.testing.assert_allclose(measured, amp*c.SOURCE_RMS, rtol=1e-6)

    def test_stimulus_band_and_fades(self):
        x = c.tone()
        self.assertEqual(len(x), c.TONE_FRAMES)
        self.assertEqual(x[0], 0)
        self.assertEqual(x[-1], 0)
        self.assertTrue(np.array_equal(x, c.tone()))
        steady = x[c.PERIOD:2*c.PERIOD]
        spectrum = np.abs(np.fft.rfft(steady))
        f = np.fft.rfftfreq(c.PERIOD, 1 / c.RATE)
        self.assertLess(max(spectrum[(f < 200) | (f > 8000)]), 1e-10)
        self.assertAlmostEqual(np.sqrt(np.mean(steady**2)), 10 ** (-30/20), places=10)
        self.assertLess(np.max(np.abs(x)), 0.18)

    def test_silence_is_not_a_measurement(self):
        with self.assertRaisesRegex(c.CalError, 'tone'):
            c.measure_capture(self.scene(0, 0))

    def test_clipping(self):
        x = self.scene()
        x[c.RATE * 2] = 1
        with self.assertRaisesRegex(c.CalError, 'clipping'):
            c.measure_capture(x)

    def test_drift(self):
        x = self.scene()
        x[c.RATE:5*c.RATE] *= np.linspace(0.94, 1.06, 4*c.RATE)
        with self.assertRaisesRegex(c.CalError, 'variation'):
            c.measure_capture(x)

    def test_empty_capture_is_not_zero_rms(self):
        with self.assertRaisesRegex(c.CalError, 'frames'):
            c.measure_capture(np.array([]))

    def test_background_music_rejected(self):
        x = self.scene() + 0.02*np.sin(879*np.arange(7*c.RATE)*2*np.pi/c.RATE)
        with self.assertRaisesRegex(c.CalError, 'background'):
            c.measure_capture(x)


class FitTests(unittest.TestCase):
    def simulated_round(self, gains, ratio, exponent=1):
        rows = []
        for level in c.LEVELS:
            for pair in range(3):
                desired = ratio(level) * (gains[0]/gains[1])**exponent
                m = lambda val: c.Metric(10, 8, 1, 0.1, val, 0.001, val, 40, 0.1, 0.04, 0.8)
                rows.append(c.Pair(level, pair+1, m(desired*0.01), m(0.01)))
        return rows

    def test_constant_gain_requires_independent_adjusted_sweep(self):
        probes = []
        def measure(gains):
            probes.append(gains)
            return self.simulated_round(gains, lambda level: 1.25)
        result = c.search_gain(measure)
        self.assertEqual(result.status, 'matched')
        self.assertEqual(len(probes), 2)
        self.assertAlmostEqual(result.gain_left, 0.8)
        self.assertEqual(result.gain_right, 1)

    def test_nonconstant_ratio_needs_curve(self):
        result = c.search_gain(lambda gains: self.simulated_round(gains, lambda level: 1 + (level-40)/1000))
        self.assertEqual(result.status, 'needs_curve')
        self.assertIsNone(result.gain_left)

    def test_iteration_cap_for_nonresponsive_path(self):
        probes = []
        def measure(gains):
            probes.append(gains)
            return self.simulated_round(gains, lambda level: 1.08, exponent=0)
        result = c.search_gain(measure)
        self.assertEqual(result.status, 'unstable')
        self.assertEqual(len(probes), c.MAX_SWEEPS)

    def test_failed_meter_has_no_zero_result(self):
        def measure(gains):
            raise c.CalError('capture frames')
        with self.assertRaisesRegex(c.CalError, 'frames'):
            c.search_gain(measure)

    def test_reports_reject_waveform(self):
        with self.assertRaises((TypeError, ValueError)):
            c.report_json({'samples': np.ones(8)})
        report = c.search_gain(lambda gains: self.simulated_round(gains, lambda level: 0.9))
        text = c.report_json(report)
        self.assertIn('uncertainty_pct', text)
        self.assertNotIn('samples', text)
        self.assertGreater(len(c.report_csv(report).splitlines()), 30)


class HardwareBoundaryTests(unittest.TestCase):
    def test_builtin_exact_pin_rejects_bluetooth_default_and_ambiguous(self):
        from street_live import MIC, select_mic
        device = dict(name=MIC, max_input_channels=1, default_samplerate=48000, hostapi=0)
        bt = dict(device, name='Станция Стрит', default_samplerate=8000)
        props = dict(_name=MIC, coreaudio_device_input=1, coreaudio_device_srate=48000,
                     coreaudio_device_transport='coreaudio_device_type_builtin')
        self.assertEqual(select_mic([bt, device], [{'name':'Core Audio'}], [props]), 1)
        with self.assertRaises(c.CalError):
            select_mic([bt, device], [{'name':'Core Audio'}], [dict(props, coreaudio_device_transport='coreaudio_device_type_bluetooth')])
        with self.assertRaises(c.CalError):
            select_mic([bt, device, device], [{'name':'Core Audio'}], [props])

    def test_channel_index_and_exact_ssh_route(self):
        from street_live import LEFT, RIGHT, pcm_payload, playback_command, ssh_args
        for speaker, ix in ((LEFT, 0), (RIGHT, 1)):
            data = np.frombuffer(pcm_payload(speaker, 1), dtype='<i2').reshape(-1, 2)
            self.assertEqual(len(data), c.TONE_FRAMES)
            self.assertTrue(data[:, ix].any())
            self.assertFalse(data[:, 1-ix].any())
            command = playback_command(speaker)
            self.assertIn(f'-D street_{speaker.side}', command)
            self.assertIn('-f S16_LE -r 48000 -c 2', command)
            args = ssh_args(speaker, command)
            self.assertEqual(args[0:2], ['ssh', '-T'])
            self.assertEqual(args[-2], 'station-left' if ix == 0 else 'station-right')
            self.assertIn(speaker.mac, args[-1])

    def test_failed_ssh_never_returns_measurement(self):
        import subprocess
        from dataclasses import replace
        from street_live import LEFT, RIGHT, transport
        configured = replace(LEFT, mac='06:00:00:00:00:10')
        result = subprocess.CompletedProcess([], 255, b'', b'private details')
        with patch('street_live.LEFT', configured), patch('street_live.SPEAKERS', (configured, RIGHT)), \
                patch('street_live.subprocess.run', return_value=result):
            with self.assertRaisesRegex(c.CalError, 'rc=255'):
                transport(configured, 'true', 'preflight')

    def test_missing_or_example_configuration_refuses_ssh(self):
        from street_live import LEFT, RIGHT, configure_live, transport
        with patch('street_live.subprocess.run') as run:
            for env in ({}, dict(STEREO_LEFT_MAC=LEFT.mac, STEREO_RIGHT_MAC=RIGHT.mac)):
                with patch.dict('os.environ', env, clear=True), self.assertRaisesRegex(c.CalError, 'explicit'):
                    configure_live()
            with self.assertRaisesRegex(c.CalError, 'configure'):
                transport(LEFT, 'true', 'preflight')
            run.assert_not_called()

    def test_no_hardware_default_or_incomplete_live_gates(self):
        from street_live import cli
        with patch('street_live.run_live', side_effect=AssertionError('device touched')), redirect_stdout(StringIO()), redirect_stderr(StringIO()):
            self.assertEqual(cli([]), 0)
            for args in (['--live'], ['--position-confirmed'], ['--pilot']):
                with self.assertRaises(SystemExit) as e:
                    cli(args)
                self.assertEqual(e.exception.code, 2)

    def test_ring_wrap_and_bad_frame_rejection(self):
        from street_live import Ring
        ring = Ring(8)
        x = np.arange(6, dtype='float32')[:,None]
        ring.callback(x, 6, None, False)
        ring.callback(x, 6, None, False)
        np.testing.assert_array_equal(ring.read(4, 12), [4,5,0,1,2,3,4,5])
        with self.assertRaisesRegex(c.CalError, 'frames'):
            ring.read(0, 12)
        ring.callback(x, 0, None, False)
        with self.assertRaisesRegex(c.CalError, 'frames'):
            ring.read(6, 12)

    def test_audit_io_failure_cannot_block_master_restoration(self):
        import subprocess
        from street_live import LEFT, Session, Snapshot, mixer_read
        amp = lambda name: f"Simple mixer control '{name}',0\nMono: Playback 366 [67%] [-11.50dB]\n"
        text = ("Simple mixer control 'Master',0\nLimits: Playback 0 - 255\nMono: Playback 179 [70%]\n"
                "Simple mixer control 'Bluetooth Master',0\nMono: Playback 255 [100%] [0.00dB]\n"
                + amp('speaker Acm8625 AMP ChL') + amp('speaker Acm8625 AMP ChR'))
        class BrokenAudit:
            def write(self, message):
                raise OSError('disk full')
        session = Session(BrokenAudit())
        session.touched.add(LEFT)
        session.snapshots[LEFT] = Snapshot('boot-id', '0'*64, mixer_read(text))
        sp = subprocess.CompletedProcess([], 0, text.encode(), b'')
        with patch('street_live.transport', return_value=sp) as ssh:
            session.restore()
        self.assertEqual(ssh.call_count, 1)
        self.assertIn('sset Master 179', ssh.call_args.args[1])
