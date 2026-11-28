#!/usr/bin/env python3
"""Fixed-Mac-mic Street calibration. No device access on import/default."""
import csv
import io
import json
import math
from dataclasses import asdict, dataclass
from functools import lru_cache

import numpy as np

RATE = 48000
PERIOD = RATE // 5
TONE_FRAMES = 16 * PERIOD
LEVELS = (40, 50, 60, 70, 80)
SOURCE_RMS = 10 ** (-30 / 20)
SOURCE_PEAK = 0.18
MAX_BACKGROUND = 10 ** (-45 / 20)
MIN_SNR_DB = 26
RING_SECONDS = 24


class CalError(RuntimeError):
    pass


@lru_cache(maxsize=1)
def pink_period():
    freq = np.fft.rfftfreq(PERIOD, 1 / RATE)
    band = (freq >= 200) & (freq <= 8000)
    rng = np.random.default_rng(51427)
    spectrum = np.zeros(len(freq), complex)
    spectrum[band] = np.exp(2j * np.pi * rng.random(int(band.sum()))) / np.sqrt(freq[band])
    x = np.fft.irfft(spectrum, n=PERIOD)
    x *= SOURCE_RMS / np.sqrt(np.mean(x * x))
    if np.max(np.abs(x)) > SOURCE_PEAK:
        raise CalError('source peak exceeds headroom')
    x.setflags(write=False)
    return x


def tone():
    x = np.tile(pink_period(), TONE_FRAMES // PERIOD)
    ramp = np.sin(np.linspace(0, np.pi / 2, PERIOD // 2)) ** 2
    x[:len(ramp)] *= ramp
    x[-len(ramp):] *= ramp[::-1]
    return x


FREQ = np.fft.rfftfreq(PERIOD, 1 / RATE)
BAND = (FREQ >= 200) & (FREQ <= 8000)
MIN_POWER = 10 ** (-74 / 10)


def power_blocks(blocks):
    # One complete excitation period per block: a taper would weight the
    # deterministic crest differently when the unsynchronized onset shifts.
    spec = np.fft.rfft(blocks, axis=-1)[..., BAND]
    return 2 * np.sum(np.abs(spec)**2, axis=-1) / PERIOD**2


def quiet_power(x):
    if len(x) < 2*PERIOD or not np.all(np.isfinite(x)):
        raise CalError('invalid background capture frames')
    if np.max(np.abs(x)) >= 0.98:
        raise CalError('capture clipping')
    blocks = x[:len(x) // PERIOD * PERIOD].reshape(-1, PERIOD)
    powers = power_blocks(blocks)
    if np.max(powers) > MAX_BACKGROUND**2:
        raise CalError('background not quiet')
    return powers


@dataclass(frozen=True)
class Metric:
    frame_count: int
    used_frames: int
    onset_offset_s: float
    peak: float
    raw_rms: float
    noise_rms: float
    corrected_rms: float
    snr_db: float
    variation_pct: float
    uncertainty_pct: float
    stimulus_correlation: float


def measure_capture(x):
    """Endpoint windows bracket one stimulus, at unknown SSH/acoustic latency."""
    x = np.asarray(x)
    if x.ndim != 1 or len(x) < TONE_FRAMES + 4*PERIOD or len(x) > RATE*RING_SECONDS:
        raise CalError('invalid capture frames')
    if not np.all(np.isfinite(x)):
        raise CalError('invalid capture samples')
    peak = float(np.max(np.abs(x)))
    if peak >= 0.98:
        raise CalError('capture clipping')
    bg = np.concatenate((quiet_power(x[:2*PERIOD]), quiet_power(x[-2*PERIOD:])))
    floor = float(np.mean(bg))
    hop = PERIOD // 2
    frames = np.lib.stride_tricks.sliding_window_view(x, PERIOD)[::hop]
    # Lag-one-period coherence identifies the repeated source without SSH clock sync.
    unwin = np.fft.rfft(frames, axis=-1)
    unwin[:, ~BAND] = 0
    filtered = np.fft.irfft(unwin, n=PERIOD, axis=-1)
    a, b = filtered[:-2], filtered[2:]
    ea, eb = np.mean(a*a, axis=-1), np.mean(b*b, axis=-1)
    with np.errstate(invalid='ignore', divide='ignore'):
        coh = np.mean(a*b, axis=-1) / np.sqrt(ea*eb)
    strong = (coh >= 0.70) & (np.minimum(ea, eb) >= max(MIN_POWER, floor * 10**(MIN_SNR_DB/10)))
    changes = np.diff(np.r_[False, strong, False].astype(int))
    runs = [(int(i), int(j)) for i, j in zip(np.flatnonzero(changes == 1), np.flatnonzero(changes == -1)) if j-i >= 24]
    if len(runs) != 1 or not 24 <= runs[0][1] - runs[0][0] <= 32:
        raise CalError('tone missing, weak/SNR low, or mis-timed')
    i, j = runs[0]
    if i < 3 or (j + 3)*hop + 2*PERIOD > len(x):
        raise CalError('tone overlaps background window')
    steady = frames[i+4:j-3:2]
    # Reject an unrelated periodic source: some phase of the excitation must match.
    spec = np.fft.rfft(np.mean(steady, axis=0))
    spec[~BAND] = 0
    ref = pink_period()
    cross = np.fft.irfft(spec * np.conj(np.fft.rfft(ref)), n=PERIOD)
    norm = np.linalg.norm(np.fft.irfft(spec, n=PERIOD))*np.linalg.norm(ref)
    match = float(np.max(np.abs(cross))/norm) if norm else 0.0
    if match < 0.14:
        raise CalError('tone signature mismatch')
    raw = power_blocks(steady)
    corrected = raw - floor
    if min(corrected) < max(MIN_POWER, floor * 10**(MIN_SNR_DB/10)):
        raise CalError('tone SNR too low')
    per_rms = np.sqrt(corrected)
    rms = float(np.sqrt(np.mean(corrected)))
    variation = float(np.max(np.abs(per_rms / rms - 1)))
    if variation > 0.025:
        raise CalError(f'post-latency level variation: movement/noise/AGC possible; variation_pct={100*variation:.3f}; block_rms={np.round(per_rms, 7).tolist()}; noise_rms={math.sqrt(floor):.7f}')
    # Empirical estimate, not a statistical confidence interval or a calibration certificate.
    block_se = float(np.std(per_rms, ddof=1) / np.sqrt(len(per_rms)) / rms)
    bg_bound = float(np.max(np.abs(bg-floor)) / (2*rms*rms))
    snr = float(10*np.log10(rms*rms / max(floor, 1e-20)))
    return Metric(len(x), steady.size, i*hop/RATE, peak, float(np.sqrt(np.mean(raw))),
                  math.sqrt(floor), rms, snr, 100*variation, 100*(2*block_se + bg_bound), match)


MAX_SWEEPS = 3
PAIR_COUNT = 3
MIN_GAIN = 10 ** (-6 / 20)
LIMIT = math.log(201 / 199)  # 1% symmetric amplitude difference


@dataclass(frozen=True)
class Pair:
    level_pct: int
    repetition: int
    left: Metric
    right: Metric


@dataclass(frozen=True)
class LevelFit:
    level_pct: int
    ratio_left_to_right: float
    signed_error_pct: float
    upper_error_pct: float
    repeatability_pct: float


@dataclass(frozen=True)
class Sweep:
    gain_left: float
    gain_right: float
    levels: tuple[LevelFit, ...]
    pairs: tuple[Pair, ...]


@dataclass(frozen=True)
class Result:
    status: str
    reason: str
    gain_left: float | None
    gain_right: float | None
    sweeps: tuple[Sweep, ...]
    source: str
    deployed: bool = False
    target_pct: float = 1.0
    source_steady_dbfs: int = -30


def search_gain(measure, source='fixture', history=None):
    """Estimate relative attenuation, then independently remeasure adjusted PCM."""
    history = [] if history is None else history
    relative = 0.0  # log(gain_left / gain_right)
    status, reason = 'unstable', 'iteration_cap'
    for trial in range(MAX_SWEEPS):
        gains = (math.exp(min(0, relative)), math.exp(min(0, -relative)))
        pairs = tuple(measure(gains))
        expected = {(l, r) for l in LEVELS for r in range(1, PAIR_COUNT+1)}
        if len(pairs) != len(expected) or {(p.level_pct, p.repetition) for p in pairs} != expected:
            raise CalError('incomplete paired captures')
        fits, bounds = [], []
        for level in LEVELS:
            selected = [p for p in pairs if p.level_pct == level]
            if any(m.frame_count <= 0 or m.used_frames <= 0 or not math.isfinite(m.corrected_rms)
                   or m.corrected_rms <= 0 or not 0 <= m.uncertainty_pct < 100
                   for p in selected for m in (p.left, p.right)):
                raise CalError('invalid paired metrics')
            logs = [math.log(p.left.corrected_rms / p.right.corrected_rms) for p in selected]
            u = [-math.log1p(-max(p.left.uncertainty_pct, p.right.uncertainty_pct)/100)*2 for p in selected]
            lo, hi = min(v-d for v,d in zip(logs,u)), max(v+d for v,d in zip(logs,u))
            med = float(np.median(logs))
            fits.append(LevelFit(level, math.exp(med), 200*math.tanh(med/2),
                                 200*math.tanh(max(abs(lo),abs(hi))/2), 100*(hi-lo)/2))
            bounds.append((lo, hi))
        history.append(Sweep(*gains, tuple(fits), pairs))
        if any(f.repeatability_pct > 0.85 for f in fits):
            status, reason = 'unstable', 'paired_repeatability'
            break
        if trial and all(f.upper_error_pct <= 1 for f in fits):
            return Result('matched', 'independent_test_stimulus', *gains, tuple(history), source)
        lo, hi = min(b[0] for b in bounds), max(b[1] for b in bounds)
        if hi-lo > 2*LIMIT:
            status, reason = 'needs_curve', 'no_common_constant_within_1pct'
            break
        if not all(f.upper_error_pct <= 1 for f in fits):
            relative -= (lo+hi)/2
        if abs(relative) > -math.log(MIN_GAIN):
            status, reason = 'unstable', 'attenuation_cap_6db'
            break
    return Result(status, reason, None, None, tuple(history), source)


def report_json(result):
    if type(result) is not Result:
        raise TypeError('only calibration Result can be serialized')
    return json.dumps(asdict(result), allow_nan=False, ensure_ascii=False, indent=2)


def report_csv(result):
    if type(result) is not Result:
        raise TypeError('only calibration Result can be serialized')
    out = io.StringIO()
    cols = ('status', 'reason', 'source', 'deployed', 'recommended_left', 'recommended_right',
            'sweep', 'gain_left', 'gain_right', 'level_pct', 'repetition', 'speaker',
            'ratio_left_to_right', 'signed_error_pct', 'upper_error_pct', 'repeatability_pct',
            *Metric.__dataclass_fields__)
    writer = csv.DictWriter(out, fieldnames=cols, lineterminator='\n')
    writer.writeheader()
    common = dict(status=result.status, reason=result.reason, source=result.source, deployed=0,
                  recommended_left=result.gain_left, recommended_right=result.gain_right)
    if not result.sweeps:
        writer.writerow(common)
    for n, sweep in enumerate(result.sweeps, 1):
        for pair in sweep.pairs:
            fit = next(f for f in sweep.levels if f.level_pct == pair.level_pct)
            for side in ('left', 'right'):
                writer.writerow(dict(**common, sweep=n, gain_left=sweep.gain_left,
                                     gain_right=sweep.gain_right, repetition=pair.repetition, speaker=side,
                                     **asdict(fit), **asdict(getattr(pair, side))))
    return out.getvalue().rstrip('\n')
