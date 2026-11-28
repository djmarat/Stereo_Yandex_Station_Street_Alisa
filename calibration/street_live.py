#!/usr/bin/env python3
"""Guarded command line; the Mac is the only recording source."""
import argparse
import ctypes
import hashlib
import json
import os
import re
import resource
import shlex
import signal
import subprocess
import sys
import tempfile
import threading
import time
from dataclasses import replace, asdict, dataclass
from pathlib import Path

import numpy as np

from calibrate import (CalError, LEVELS, MIN_GAIN, PAIR_COUNT, PERIOD, RATE, RING_SECONDS,
                       SOURCE_PEAK, TONE_FRAMES, Pair, Result, measure_capture, quiet_power,
                       report_csv, report_json, search_gain, tone)

MIC = 'Микрофон MacBook Pro'
CONFIG = '/run/street-stereo-runtime-v1/route-alsa.conf'
CONTROLLER = '/bkupgrade/data/street-stereo-v1/stereoctl'
PILOT_FORMAT = re.compile(rb'Signed 16 bit Little Endian, Rate 48000 Hz, Stereo')
GUARD_OPTIONS = ['-oStrictHostKeyChecking=yes', '-oUpdateHostKeys=no', '-oControlPath=none']


@dataclass(frozen=True)
class Speaker:
    side: str
    mac: str
    role: str
    phase: str
    channel: int


LEFT = Speaker('left', '02:00:00:00:00:10', 'old', 'source-linked', 0)
RIGHT = Speaker('right', '02:00:00:00:00:20', 'right', 'renderer-linked', 1)
SPEAKERS = (LEFT, RIGHT)


def select_mic(devices, hosts, props):
    info = [x for x in props if x.get('_name') == MIC]
    if len(info) != 1 or (info[0].get('coreaudio_device_transport'),
                          info[0].get('coreaudio_device_input'),
                          info[0].get('coreaudio_device_srate')) != ('coreaudio_device_type_builtin', 1, RATE):
        raise CalError('system_profiler does not corroborate unique built-in mono 48 kHz input')
    matches = [i for i, d in enumerate(devices) if d['name'] == MIC]
    if len(matches) != 1:
        raise CalError('exact PortAudio microphone name absent or ambiguous')
    i = matches[0]
    d = devices[i]
    if hosts[d['hostapi']]['name'] != 'Core Audio' or d['max_input_channels'] != 1 or d['default_samplerate'] != RATE:
        raise CalError('unexpected PortAudio input geometry or host')
    return i


def mic_auth():
    """AVFoundation status query only: never calls requestAccess or opens PCM."""
    try:
        av = ctypes.CDLL('/System/Library/Frameworks/AVFoundation.framework/AVFoundation')
        rt = ctypes.CDLL('/usr/lib/libobjc.A.dylib')
        lookup = rt.objc_getClass
        lookup.argtypes, lookup.restype = [ctypes.c_char_p], ctypes.c_void_p
        sel = rt.sel_registerName
        sel.argtypes, sel.restype = [ctypes.c_char_p], ctypes.c_void_p
        objc = rt.objc_msgSend
        objc.argtypes, objc.restype = [ctypes.c_void_p]*3, ctypes.c_long
        obj, audio = lookup(b'AVCaptureDevice'), ctypes.c_void_p.in_dll(av, 'AVMediaTypeAudio').value
        if not obj or not audio:
            return -1
        return int(objc(obj, sel(b'authorizationStatusForMediaType:'), audio))
    except (AttributeError, OSError, ValueError):
        return -1


def device_metadata():
    if sys.platform != 'darwin':
        raise CalError('a local Mac is required')
    try:
        import sounddevice as sd
        raw = subprocess.check_output(['/usr/sbin/system_profiler', '-json', '-detailLevel', 'mini',
                                       'SPAudioDataType'], timeout=10, stderr=subprocess.DEVNULL)
        props = [x for group in json.loads(raw)['SPAudioDataType'] for x in group.get('_items', [])]
        devices, hosts = sd.query_devices(), sd.query_hostapis()
        mic = select_mic(devices, hosts, props)
    except CalError:
        raise
    except Exception as exc:
        raise CalError(f'device enumeration failed: {type(exc).__name__}') from None
    status = mic_auth()
    meta = dict(selected_index=mic, selected_name=MIC, transport='builtin', channels=1,
                sample_rate_hz=RATE, host='Core Audio', microphone_authorization=status,
                inputs=[dict(index=i, name=d['name'], channels=d['max_input_channels'],
                             sample_rate_hz=d['default_samplerate'], host=hosts[d['hostapi']]['name'],
                             default_input=(i == hosts[d['hostapi']]['default_input_device']))
                        for i,d in enumerate(devices) if d['max_input_channels']])
    return sd, meta


def configure_live():
    """Load two explicitly configured Wi-Fi MACs before any device or SSH access."""
    global LEFT, RIGHT, SPEAKERS
    macs = tuple(os.environ.get(name, '').lower() for name in ('STEREO_LEFT_MAC', 'STEREO_RIGHT_MAC'))
    if len(set(macs)) != 2 or not all(
            re.fullmatch(r'([0-9a-f]{2}:){5}[0-9a-f]{2}', mac)
            and not mac.startswith('02:00:00:00:00:') and mac != '00:00:00:00:00:00'
            and mac[1] in '02468ace' for mac in macs):
        raise CalError('explicit non-example Wi-Fi MACs required: STEREO_LEFT_MAC and STEREO_RIGHT_MAC')
    LEFT, RIGHT = replace(LEFT, mac=macs[0]), replace(RIGHT, mac=macs[1])
    SPEAKERS = (LEFT, RIGHT)


def ssh_args(speaker, command):
    if speaker not in SPEAKERS:
        raise CalError('unknown speaker')
    alias = 'station-left' if speaker == LEFT else 'station-right'
    return ['ssh', '-T', '-oBatchMode=yes', '-oConnectTimeout=8', '-oServerAliveInterval=5',
            *GUARD_OPTIONS, alias, command]


def guard(speaker, boot=None):
    if speaker not in SPEAKERS:
        raise CalError('unknown speaker')
    out = f'set -e; export LC_ALL=C; ulimit -c 0; test "$(cat /sys/class/net/wlan0/address)" = {speaker.mac}; '
    if boot:
        out += f'test "$(cat /proc/sys/kernel/random/boot_id)" = {shlex.quote(boot)}; '
    return out


def guard_route(digest):
    if not re.fullmatch(r'[0-9a-f]{64}', digest):
        raise CalError('invalid route hash')
    return f'test "$(sha256sum {CONFIG} | cut -d " " -f1)" = {digest}; '


def transport(speaker, command, phase, pcm=None, timeout=16):
    if speaker not in SPEAKERS or speaker.mac.startswith('02:00:00:00:00:'):
        raise CalError('configure live Wi-Fi MACs before SSH')
    try:
        proc = subprocess.run(ssh_args(speaker, command), stdin=subprocess.DEVNULL if pcm is None else None,
                              input=pcm, capture_output=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise CalError(f'{speaker.side} {phase}: {type(exc).__name__}; do not replay an ambiguous playback') from None
    if proc.returncode:
        raise CalError(f'{speaker.side} {phase}: SSH/remote rc={proc.returncode}')
    return proc


def bounded(command, seconds):
    # Duplicate stdin explicitly: async POSIX commands otherwise get /dev/null.
    script = ('exec 3<&0; ' + command + ' <&3 & child=$!; '
              'tick=$(awk \'{print $22}\' /proc/$child/stat 2>/dev/null); '
              'same_child() { test -n "$tick" && test "$(awk \'{print $22}\' /proc/$child/stat 2>/dev/null)" = "$tick"; }; '
              f'( exec 3<&-; sleep {int(seconds)}; same_child && kill -KILL "$child"; ) </dev/null >/dev/null 2>&1 & timer=$!; '
              'trap \'same_child && kill -KILL "$child"; kill "$timer" 2>/dev/null; exit 125\' HUP INT TERM; '
              'wait "$child"; result=$?; kill "$timer" 2>/dev/null; wait "$timer" 2>/dev/null; '
              'exit "$result"')
    return 'sh -c ' + shlex.quote(script)


def playback_command(speaker, boot=None, digest=None, prefix='', payload_sha=None):
    if speaker not in SPEAKERS:
        raise CalError('unknown speaker')
    if payload_sha is not None and not re.fullmatch(r'[0-9a-f]{64}', payload_sha):
        raise CalError('invalid synthetic payload digest')
    prebuffer = ('test "$(awk \'$2=="/run"{print $3}\' /proc/mounts)" = tmpfs; '
                 'umask 077; d=$(mktemp -d /run/street-cal-XXXXXX); '
                 'export STREET_CAL_SOURCE="$d/source.raw"; '
                 'trap \'rm -f "$STREET_CAL_SOURCE"; rmdir "$d"\' EXIT; '
                 'trap \'exit 125\' HUP INT TERM; '
                 + bounded('dd of="$STREET_CAL_SOURCE" bs=65536 2>/dev/null', 10) + '; '
                 + f'test "$(wc -c < "$STREET_CAL_SOURCE")" = {TONE_FRAMES*4}; ')
    if payload_sha:
        prebuffer += f'test "$(sha256sum "$STREET_CAL_SOURCE" | cut -d " " -f1)" = {payload_sha}; '
    return (guard(speaker, boot) + (guard_route(digest) if digest else '') + prefix + prebuffer +
            bounded(f'env ALSA_CONFIG_PATH={CONFIG} '
            f'/usr/bin/aplay -v -D street_{speaker.side} -t raw -f S16_LE -r 48000 -c 2 "$STREET_CAL_SOURCE"', 10))


def pcm_payload(speaker, gain, zeros=False):
    if speaker not in SPEAKERS or not MIN_GAIN <= gain <= 1:
        raise CalError('unsafe stimulus gain/speaker')
    pcm = np.zeros((TONE_FRAMES, 2), dtype='<i2')
    if not zeros:
        x = tone() * gain
        if np.max(np.abs(x)) > SOURCE_PEAK:
            raise CalError('unsafe source peak')
        pcm[:, speaker.channel] = np.rint(x * 32767).astype('<i2')
    return pcm.tobytes()


class Ring:
    def __init__(self, capacity=RATE * RING_SECONDS):
        self.buffer = np.zeros(capacity, dtype=np.float32)
        self.total = 0
        self.bad = False
        self.lock = threading.Lock()

    def callback(self, data, frames, timing, status):
        with self.lock:
            if status or frames <= 0 or frames > len(self.buffer) or data.shape != (frames, 1):
                self.bad = True
                return
            start = self.total % len(self.buffer)
            first = min(frames, len(self.buffer)-start)
            self.buffer[start:start+first] = data[:first, 0]
            self.buffer[:frames-first] = data[first:, 0]
            self.total += frames

    def mark(self):
        with self.lock:
            if self.bad:
                raise CalError('bad microphone frames/overflow')
            return self.total

    def read(self, start, end):
        with self.lock:
            if self.bad or not max(0, self.total-len(self.buffer)) <= start < end <= self.total:
                raise CalError('bad or insufficient microphone frames')
            start %= len(self.buffer)
            end %= len(self.buffer)
            if end > start:
                return self.buffer[start:end].copy()
            return np.concatenate((self.buffer[start:], self.buffer[:end]))

    def after(self, start, frames):
        until = time.monotonic() + frames / RATE + 1.5
        while (end := self.mark()) < start + frames:
            if time.monotonic() >= until:
                raise CalError('microphone did not deliver required positive frames')
            time.sleep(0.025)
        return end

    def clear(self):
        with self.lock:
            self.buffer.fill(0)


MIXER = "amixer -R sget Master; amixer -R sget 'Bluetooth Master'; amixer -R sget 'speaker Acm8625 AMP ChL'; amixer -R sget 'speaker Acm8625 AMP ChR'; "


@dataclass(frozen=True)
class Mixer:
    raw: tuple[int, ...]
    pct: tuple[int, ...]
    switches: tuple[str, ...]
    amps: tuple[tuple[int, float], ...]
    bt: tuple[tuple[int, float], ...]


def mixer_read(text):
    parts = dict(re.findall(r"^Simple mixer control '([^'\n]+)',0[^\n]*\n(.*?)(?=^Simple mixer control |\Z)",
                            text, re.M | re.S))
    master = parts.get('Master', '')
    if not re.search(r'Limits: Playback 0 - 255\b', master):
        raise CalError('Master limits not 0..255')
    values = re.findall(r'Playback (\d+) \[(\d+)%\]([^\n]*)', master)
    if not 1 <= len(values) <= 2:
        raise CalError('Master playback value missing/ambiguous')
    flags = tuple(next(iter(re.findall(r'\[(on|off)\]', v[2])), '') for v in values)
    if 'off' in flags:
        raise CalError('Master muted')

    def db(name):
        vals = tuple((int(a), float(b)) for a,b in re.findall(
            r'(?:Playback |Mono: )(\d+) \[\d+%\] \[([-+]?\d+(?:\.\d+)?)dB\]', parts.get(name, '')))
        if not vals:
            raise CalError(f'{name} readback missing')
        return vals
    amps = db('speaker Acm8625 AMP ChL') + db('speaker Acm8625 AMP ChR')
    bt = db('Bluetooth Master')
    if len(amps) != 2 or amps[0] != amps[1] or any(not 0 <= v[0] <= 511 or v[1] > 0 for v in amps):
        raise CalError('AMP channels disagree or exceed safe range')
    if any(v != (255, 0.0) for v in bt):
        raise CalError('Bluetooth Master no longer matches reference settings')
    return Mixer(tuple(int(v[0]) for v in values), tuple(int(v[1]) for v in values), flags, amps, bt)


@dataclass(frozen=True)
class Snapshot:
    boot: str
    digest: str
    mixer: Mixer


def verify_route(text):
    stripped = '\n'.join(l.split('#', 1)[0] for l in text.splitlines())
    # Match only the known include and two exact route definitions; a changed file is a new experiment.
    route = r'pcm\.street_{side}\s*\{{\s*type\s+route\s+slave\.pcm\s+"bluetooth"\s+slave\.channels\s+2\s+ttable\.{ch}\.0\s+1\s+ttable\.{ch}\.1\s+1\s+hint\s*\{{\s*show\s+on;\s*description\s+"Street stereo {side}";\s*\}}\s*\}}'
    expr = r'\s*</usr/share/alsa/alsa\.conf>\s*' + r'\s*'.join(
        route.format(side=s.side, ch=s.channel) for s in SPEAKERS) + r'\s*'
    if not re.fullmatch(expr, stripped):
        raise CalError('runtime route is not the known unit-gain stereo definition')


def format_probe_metrics(captured):
    # A zero-source format check is not a measurement of room silence.
    if len(captured) < PERIOD or not np.all(np.isfinite(captured)):
        raise CalError('invalid format probe microphone frames')
    peak = float(np.max(np.abs(captured)))
    if peak >= 0.98:
        raise CalError('capture clipping')
    return dict(observed_peak=peak, observed_rms=float(np.sqrt(np.mean(captured*captured))))


class Session:
    def __init__(self, audit, levels=LEVELS):
        self.levels = levels
        self.audit = audit
        self.deadline = time.monotonic() + 900
        self.snapshots = {}
        self.expected_mixers = {}
        self.touched = set()
        self.ring = Ring()
        self.restoring = False

    def note(self, phase, **data):
        try:
            self.audit.write(json.dumps(dict(utc_unix=time.time(), phase=phase, **data), allow_nan=False)+'\n')
            self.audit.flush()
            os.fsync(self.audit.fileno())
        except OSError:
            if not self.restoring:
                raise

    def remote(self, speaker, command, phase, pcm=None, limit=16):
        if phase != 'restore' and time.monotonic() > self.deadline:
            raise CalError('session deadline')
        self.note('dispatch', action=phase, speaker=speaker.side, payload_frames=0 if pcm is None else len(pcm)//4)
        try:
            proc = transport(speaker, command, phase, pcm, limit)
        except CalError:
            self.note('ssh_failed', action=phase, speaker=speaker.side)
            raise
        self.note('ssh_return', action=phase, speaker=speaker.side, rc=proc.returncode)
        return proc

    def preflight(self, speaker):
        proc = self.remote(speaker, guard(speaker) + (
            f'test "$(id -u)" = 0; test "$(command -v aplay)" = /usr/bin/aplay; '
            f'/usr/bin/aplay --version; command -v sh; command -v awk; command -v sleep; '
            f'cat /proc/sys/kernel/random/boot_id; {CONTROLLER} status; '
            'cat /proc/asound/card0/pcm1p/sub0/hw_params; '
            f'printf "ROUTE_BEGIN\\n"; cat {CONFIG}; printf "\\nROUTE_END\\n"; {MIXER}'), 'preflight')
        text = proc.stdout.decode('utf-8', 'replace')
        match = re.search(r'(?m)^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$', text)
        if not match or not re.search(r'(?m)^role='+speaker.role+r' intent=ENABLED phase='+speaker.phase+r'\b', text):
            raise CalError(f'{speaker.side}: stereo health or boot identity not verified')
        if any(not re.search(expr, text, re.M) for expr in (r'^format:\s+S16_LE\s*$', r'^channels:\s+2\s*$', r'^rate:\s+48000\b')):
            raise CalError(f'{speaker.side}: current dmix hardware format not verified')
        # The extra newline in ROUTE_END is only the delimiter; retain original bytes for hash.
        route = proc.stdout.split(b'ROUTE_BEGIN\n', 1)[1].split(b'\nROUTE_END\n', 1)[0]
        verify_route(route.decode())
        mixer = mixer_read(text)
        snap = Snapshot(match[0], hashlib.sha256(route).hexdigest(), mixer)
        self.snapshots[speaker] = snap
        self.expected_mixers[speaker] = mixer
        self.note('preflight_verified', speaker=speaker.side, boot=snap.boot, route_sha256=snap.digest,
                  pcm_rate=RATE, pcm_channels=2, **asdict(mixer))
        return snap

    def current_guard(self, speaker):
        snap = self.snapshots[speaker]
        return guard(speaker, snap.boot) + guard_route(snap.digest)

    def volume(self, speaker, raw, percent=None, restore=False):
        snap = self.snapshots[speaker]
        phase = 'restore' if restore else 'set_master'
        if restore:
            head = guard(speaker, snap.boot)  # restore only Master even if controller/route changed
        else:
            head = self.current_guard(speaker)
        command = bounded(f'amixer -R sset Master {shlex.quote(",".join(map(str, raw)))} >/dev/null', 3) + '; '
        self.note('master_intent', action=phase, speaker=speaker.side, raw=raw)
        if not restore:
            self.touched.add(speaker)  # even a lost network receipt may mean it changed
        proc = self.remote(speaker, head + command + 'sleep 1; ' + MIXER, phase)
        got = mixer_read(proc.stdout.decode('utf-8', 'replace'))
        if got.raw != raw or got.switches != snap.mixer.switches or (percent is not None and
                got.pct != (percent,)*len(raw)) or (restore and got != snap.mixer):
            raise CalError(f'{speaker.side} {phase}: exact Master/mixer readback mismatch')
        self.note('master_verified', speaker=speaker.side, raw=got.raw, pct=got.pct)
        self.expected_mixers[speaker] = got

    def capture_one(self, speaker, gain, expected_raw, zeros=False):
        start = self.ring.mark()
        end = self.ring.after(start, RATE * 7 // 10)
        quiet = self.ring.read(start, end)
        try:
            quiet_power(quiet)
        finally:
            quiet.fill(0)
        self.note('quiet_verified', speaker=speaker.side, frames=end-start)
        snap = self.snapshots[speaker]
        payload = pcm_payload(speaker, gain, zeros)
        cmd = playback_command(speaker, snap.boot, snap.digest, MIXER, hashlib.sha256(payload).hexdigest())
        proc = self.remote(speaker, cmd, 'zero_format_probe' if zeros else 'stimulus',
                           payload, limit=23)
        got = mixer_read(proc.stdout.decode('utf-8', 'replace'))
        if got.raw != expected_raw or got.switches != snap.mixer.switches:
            raise CalError(f'{speaker.side}: live Master changed during capture')
        if got != self.expected_mixers[speaker]:
            raise CalError(f'{speaker.side}: amplifier settings changed after level settled')
        if not PILOT_FORMAT.search(proc.stderr) or any(re.search(expr, proc.stderr, re.M) is None for expr in
                (rb'^\s*format\s*:\s*S16_LE\s*$', rb'^\s*channels\s*:\s*2\s*$', rb'^\s*rate\s*:\s*48000\b')):
            raise CalError(f'{speaker.side}: aplay did not confirm negotiated S16_LE 48 kHz stereo')
        if re.search(rb'underrun|overrun|error|broken pipe', proc.stderr, re.I):
            details = [line.decode('utf-8', 'replace')[:240] for line in proc.stderr.splitlines()
                       if re.search(rb'underrun|overrun|error|broken pipe', line, re.I)]
            self.note('aplay_error', speaker=speaker.side, details=details[:4])
            raise CalError(f'{speaker.side}: aplay runtime error/xrun: {details[:4]}')
        end = self.ring.after(self.ring.mark(), RATE * 9 // 10)
        captured = self.ring.read(start, end)
        try:
            if zeros:
                self.note('zero_format_verified', speaker=speaker.side, frames=len(captured),
                          **format_probe_metrics(captured))
                return None
            m = measure_capture(captured)
            self.note('metric', speaker=speaker.side, **asdict(m))
            return m
        finally:
            captured.fill(0)

    def sweep(self, gains):
        rows = []
        for level in self.levels:
            raw = (level * 255 + 50) // 100
            expected = {s: (raw,)*len(self.snapshots[s].mixer.raw) for s in SPEAKERS}
            for s in SPEAKERS:
                self.volume(s, expected[s], level)
            if self.expected_mixers[LEFT] != self.expected_mixers[RIGHT]:
                raise CalError('speaker mixer settings differ at the same requested level')
            for rep in range(1, PAIR_COUNT+1):
                order = SPEAKERS if (rep + self.levels.index(level)) % 2 else SPEAKERS[::-1]
                for attempt in range(3):
                    self.note('pair', level_pct=level, repetition=rep, attempt=attempt + 1,
                              gain_left=gains[0], gain_right=gains[1])
                    try:
                        values = {s: self.capture_one(s, gains[s.channel], expected[s]) for s in order}
                        break
                    except CalError as exc:
                        transient = str(exc).startswith(('post-latency level variation:',
                                                         'background not quiet',
                                                         'tone missing, weak/SNR low, or mis-timed',
                                                         'tone SNR too low'))
                        if not transient or attempt == 2:
                            raise
                        self.note('pair_rejected', level_pct=level, repetition=rep,
                                  attempt=attempt + 1, reason=str(exc))
                        time.sleep(2)
                rows.append(Pair(level, rep, values[LEFT], values[RIGHT]))
        return rows

    def restore(self):
        self.restoring = True
        failures = []
        for s in SPEAKERS:
            if s in self.touched:
                try:
                    self.volume(s, self.snapshots[s].mixer.raw, restore=True)
                except (CalError, OSError, KeyboardInterrupt):
                    failures.append(s.side)
        if failures:
            raise CalError(f'Master restoration unverified on {", ".join(failures)}; inspect audit and verify manually')


def synthetic_sweep(gains):
    """Offline end-to-end meter against a room-free, known 1.25x fixture."""
    result = []
    stimulus = tone()
    for l in LEVELS:
        for r in range(1, PAIR_COUNT+1):
            pair = []
            for side in range(2):
                rng = np.random.default_rng(589 + 100*l + 10*r + side)
                x = rng.normal(0, 0.00002, RATE*6)
                begin = RATE + int(rng.integers(0, 5000))
                acoustic = ((1.25, 1.0)[side] * (0.20+l/500) * gains[side])
                x[begin:begin+TONE_FRAMES] += acoustic * stimulus
                pair.append(measure_capture(x))
            result.append(Pair(l, r, *pair))
    return result


def run_live(args):
    configure_live()
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    sd, meta = device_metadata()
    audit_dir = Path(__file__).resolve().parent
    fd, path = tempfile.mkstemp(prefix='live-', suffix='.jsonl', dir=audit_dir, text=True)
    print(f'Audit: {path}', file=sys.stderr, flush=True)
    history = []
    with os.fdopen(fd, 'w', encoding='utf-8', buffering=1) as audit:
        session = Session(audit)
        session.note('mic_metadata', **meta)
        try:
            for s in SPEAKERS:
                session.preflight(s)
            if meta['microphone_authorization'] != 3:
                raise CalError(f'Mac microphone authorization not granted/verified (AV status={meta["microphone_authorization"]}); no mic opened')
            if args.preflight:
                return dict(status='preflight_pass', deployed=False, mic=meta,
                            speakers={s.side: asdict(session.snapshots[s]) for s in SPEAKERS})
            # Re-enumerate immediately before open, so an earlier device index is never re-used blindly.
            sd, meta = device_metadata()
            if meta['microphone_authorization'] != 3:
                raise CalError('Mac microphone authorization changed; no mic opened')
            session.note('mic_open_intent', index=meta['selected_index'], sample_rate_hz=RATE)
            with sd.InputStream(device=meta['selected_index'], samplerate=RATE, channels=1,
                                dtype='float32', blocksize=480, latency='low', callback=session.ring.callback):
                session.ring.after(session.ring.mark(), RATE // 2)
                for s in SPEAKERS:
                    session.capture_one(s, 1.0, session.snapshots[s].mixer.raw, zeros=True)
                if args.pilot:
                    rows = {s.side: asdict(session.capture_one(s, 1.0, session.snapshots[s].mixer.raw))
                            for s in SPEAKERS}
                    return dict(status='pilot_only', deployed=False,
                                original_master_pct={s.side: session.snapshots[s].mixer.pct for s in SPEAKERS},
                                metrics=rows)
                return search_gain(session.sweep, source='mac_builtin_mic', history=history)
        except (OSError, IndexError, ValueError, sd.PortAudioError) as exc:
            return Result('unstable', type(exc).__name__, None, None, tuple(history), 'mac_builtin_mic')
        except (CalError, KeyboardInterrupt) as exc:
            return Result('unstable', str(exc) or 'interrupted', None, None, tuple(history), 'mac_builtin_mic')
        finally:
            session.ring.clear()
            session.restore()


def cli(argv=None):
    parser = argparse.ArgumentParser(description='Fixed built-in Mac microphone calibration; no persistent apply.')
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument('--list-devices', action='store_true', help='read Core Audio and authorization metadata; no PCM open')
    modes.add_argument('--synthetic', action='store_true', help='exercise real meter and fit with offline synthetic input')
    modes.add_argument('--live', action='store_true', help='enable hardware; also requires --position-confirmed')
    stages = parser.add_mutually_exclusive_group()
    stages.add_argument('--preflight', action='store_true', help='live gates, read-only metadata and TCC, no PCM open')
    stages.add_argument('--pilot', action='store_true', help='one tone per speaker at original Master; no volume writes')
    parser.add_argument('--position-confirmed', action='store_true', help='fixed geometry and room/music quiet confirmed by operator')
    parser.add_argument('--format', choices=('json', 'csv'), default='json')
    args = parser.parse_args(argv)
    if args.live != args.position_confirmed or ((args.pilot or args.preflight) and not args.live):
        parser.error('hardware requires --live --position-confirmed; --pilot/--preflight are live stages')
    if args.format == 'csv' and (args.pilot or args.preflight or args.list_devices):
        parser.error('metadata and pilot modes require JSON')
    if not (args.list_devices or args.synthetic or args.live):
        parser.print_help()
        return 0
    try:
        if args.list_devices:
            value = device_metadata()[1]
        elif args.synthetic:
            value = search_gain(synthetic_sweep, source='synthetic_known_ratio_1.25')
        else:
            def interrupted(signum, frame):
                raise KeyboardInterrupt
            previous = signal.signal(signal.SIGTERM, interrupted)
            try:
                value = run_live(args)
            finally:
                signal.signal(signal.SIGTERM, previous)
    except (CalError, KeyboardInterrupt, OSError) as exc:
        value = Result('unstable', str(exc) or 'interrupted', None, None, (), 'mac_builtin_mic')
    if isinstance(value, Result):
        print((report_csv if args.format == 'csv' else report_json)(value))
        return {'matched': 0, 'needs_curve': 3, 'unstable': 4}[value.status]
    print(json.dumps(value, indent=2, ensure_ascii=False, allow_nan=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(cli())
