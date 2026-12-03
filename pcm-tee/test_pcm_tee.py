import os
from pathlib import Path
import shlex
import select
import socket
import struct
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parent
BUILD = ROOT / 'build'
MAC = sys.platform == 'darwin'
FAKE = BUILD / ('libfixture.dylib' if MAC else 'libfixture.so')
TEE = BUILD / ('libtee-fixture.dylib' if MAC else 'libtee-fixture.so')
PROBE = BUILD / 'probe'
HEADER = struct.Struct('<4sHHIHHIQQQQ')
NOW = lambda: time.clock_gettime_ns(time.CLOCK_MONOTONIC)
FIXTURE_SESSION = '12345678987654321'

def compile_fixture(baseline):
    BUILD.mkdir(exist_ok=True)
    def cc(*args):
        cmd = [*shlex.split(os.getenv('CC', 'cc')), '-std=c11', '-O2', '-Wall', '-Wextra', '-Werror', '-UNDEBUG', *args]
        subprocess.run(cmd, cwd=ROOT, check=True)
    shlib = ['-dynamiclib'] if MAC else ['-shared', '-fPIC']
    cc(*shlib, 'fake.c', *([] if MAC else ['-Wl,--version-script=fixture.map']), '-o', str(FAKE))
    cc('probe.c', str(FAKE), '-pthread', *([] if MAC else ['-ldl']), '-o', str(PROBE))
    if not baseline:
        cc(*shlib, '-DPCM_TEE_TEST', '-fvisibility=hidden', 'pcm_tee.c',
           *([str(FAKE)] if MAC else ['-ldl', '-Wl,--version-script=pcm_tee.map,-z,defs']),
           '-pthread', '-o', str(TEE))

def environment(*, baseline=False, enabled=True, no_snapshot=False, session=FIXTURE_SESSION, stats=False,
                suppress=None):
    env = os.environ.copy()
    for key in ('LD_PRELOAD','DYLD_INSERT_LIBRARIES','BT_PCM_TEE_A2DP','BT_PCM_TEE_SESSION','FAKE_FORBID_SNAPSHOT','BT_PCM_TEE_STATS','BT_PCM_TEE_PLAYBACK_ROUTE','BT_PCM_TEE_SUPPRESS_LOCAL'):
        env.pop(key, None)
    if enabled:
        env['BT_PCM_TEE_A2DP'] = '1'
    if session is not None:
        env['BT_PCM_TEE_SESSION'] = session
    if no_snapshot:
        env['FAKE_FORBID_SNAPSHOT'] = '1'
    if stats:
        env['BT_PCM_TEE_STATS'] = '1'
    if suppress is not None:
        env['BT_PCM_TEE_SUPPRESS_LOCAL'] = suppress
    if not baseline:
        env['DYLD_INSERT_LIBRARIES' if MAC else 'LD_PRELOAD'] = str(TEE)
    return env

def run(cwd, case, **opts):
    return subprocess.run([str(PROBE), case], cwd=cwd, env=environment(**opts), check=True,
                          capture_output=True, timeout=8).stdout

def bind(cwd, *, mode=0o600, sub='private'):
    cwd = Path(cwd)
    # Short relative paths in fixture only; Python temporarily binds from cwd.
    (cwd / sub).mkdir(mode=0o700, exist_ok=True)
    rx = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
    rx.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8192)
    original = os.getcwd()
    try:
        os.chdir(cwd)
        rx.bind(f'{sub}/pcm.sock')
        os.chmod(f'{sub}/pcm.sock', mode)
    finally:
        os.chdir(original)
    rx.setblocking(False)
    return rx

def drain(rx):
    packets = []
    while True:
        try:
            packets.append(rx.recv(8192))
        except BlockingIOError:
            return packets

def expect(packet, rate, frames, start, end):
    assert len(packet) == HEADER.size + frames * 4, 'wrong datagram size (need versioned gap metadata)'
    magic, version, size, hz, channels, fmt, got, stamp, stream, generation, first = HEADER.unpack_from(packet)
    assert (magic, version, size, hz, channels, fmt, got) == (b'BTPC', 1, 52, rate, 2, 2, frames)
    assert stream and generation
    assert start <= stamp <= end, 'bad monotonic timestamp'
    assert packet[size:] == bytes((0x81 + i * 17) & 255 for i in range(frames * 4)), 'wrong synthetic bytes'
    return stream, generation, first

def provisioned_session(baseline):
    maximum = '18446744073709551615'
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        for token in (FIXTURE_SESSION, '1', maximum):
            start = NOW()
            run(cwd, 'packet', baseline=baseline, session=token)
            packets = drain(rx)
            assert len(packets) == 1
            assert expect(packets[0], 44100, 2, start, NOW()) == (int(token), 1, 0), 'wire session must equal the launcher value'
        for token in (None, '', '0', '00', '01', '+1', '-1', ' 1', '1 ', '1\n', '0x1',
                      '١', '1e3', '18446744073709551616', '9' * 1000):
            run(cwd, 'disabled', baseline=baseline, session=token, no_snapshot=True)
            assert not drain(rx), f'invalid session enabled capture: {token!r}'


def packet(baseline):
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        start = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        run(cwd, 'packet', baseline=baseline)
        end = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        got = drain(rx)
        assert len(got) == 1, 'expected one datagram from qualifying partial read'
        expect(got[0], 44100, 2, start, end)

def suppression(baseline):
    for opt, stats in [('1', False), ('1', True), (None, True), ('0', False), ('01', False)]:
        with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
            page = Path(cwd) / 'private/tee.stats'
            page.write_bytes(bytes(256)); page.chmod(0o600)
            start = NOW()
            case = 'suppression_packet' if opt == '1' else 'suppression_passthrough'
            p = subprocess.run([str(PROBE), case], cwd=cwd,
                               env=environment(baseline=baseline, suppress=opt, stats=stats),
                               capture_output=True, timeout=8)
            got = drain(rx)
            assert len(got) == 1
            expect(got[0], 44100, 2, start, NOW())
            assert p.returncode == 0, p.stderr.decode()
            s = struct.unpack('<64I', page.read_bytes())
            ready = int(stats and opt == '1')
            assert s[57:] == (2 * ready, ready, 0, 0, 0, 0, 0), 'suppression stats frames/readiness'
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        run(cwd, 'suppression_exclusions', baseline=baseline, suppress='1')
        assert not drain(rx)
        for opts in ({'enabled': False}, {'session': None}):
            run(cwd, 'suppression_passthrough', baseline=baseline, suppress='1', no_snapshot=True, **opts)
            assert not drain(rx)
        start = NOW()
        run(cwd, 'suppression_max', baseline=baseline, suppress='1')
        got = drain(rx)
        assert len(got) == 1
        expect(got[0], 44100, 1024, start, NOW())
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd:
        run(cwd, 'suppression_passthrough', baseline=baseline, suppress='1', no_snapshot=True)
    peer_closed(baseline, suppress='1')

def cases(baseline, name, expected):
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        start = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        run(cwd, name, baseline=baseline)
        end = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        got = drain(rx)
        assert len(got) == len(expected), f'{name}: received {len(got)} datagrams, expected {len(expected)}'
        parsed = [expect(p, rate, frames, start, end) for p, (rate, frames) in zip(got, expected)]
        assert len({x[0] for x in parsed}) == 1
        return [(x[1], x[2]) for x in parsed]

def slow(baseline):
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        start = NOW()
        with subprocess.Popen([str(PROBE), 'slow'], cwd=cwd, env=environment(baseline=baseline),
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as p:
            try:
                assert select.select([p.stdout], [], [], 8)[0], 'sender stalled with full receiver queue'
                assert p.stdout.readline() == b'PAUSE\n'
                queued = drain(rx)
                out, _ = p.communicate(b'x', timeout=8)
                assert p.returncode == 0
                assert [int(x) for x in out.split()] == [len(queued) + 1, 4000 - len(queued)]
            finally:
                if p.poll() is None: p.kill()
        end = NOW()
        after = drain(rx)
        assert 0 < len(queued) < 4000 and len(after) == 1
        opening = [expect(p, 44100, 1, start, end) for p in queued]
        last = expect(after[0], 44100, 1, start, end)
        assert opening == [(last[0], last[1], idx) for idx in range(len(opening))]
        assert last[2] == 5025, 'cursor missed dropped source frames'

def disabled(baseline):
    # No receiver, missing pathname, world-accessible directory/socket, and symlink.
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd:
        run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
        root = Path(cwd)
        (root / 'private').mkdir(mode=0o700)
        run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
        (root / 'private').rmdir()
        with bind(cwd) as rx:
            run(cwd, 'disabled', baseline=baseline, enabled=False, no_snapshot=True)
            (root / 'private').chmod(0o755)
            run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
            (root / 'private').chmod(0o700)
            (root / 'private/pcm.sock').chmod(0o666)
            run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
            (root / 'private/pcm.sock').chmod(0o600)
            (root / 'private/pcm.sock').rename(root / 'private/elsewhere')
            (root / 'private/pcm.sock').symlink_to('elsewhere')
            run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
            (root / 'private').rename(root / 'real')
            (root / 'private').symlink_to('real')
            run(cwd, 'disabled', baseline=baseline, no_snapshot=True)
            assert not drain(rx)

def streams(baseline):
    a, b, again, reconfig = cases(baseline, 'streams', [(44100, 1), (48000, 2), (44100, 1), (44100, 3)])
    assert a[1] == b[1] == reconfig[1] == 0
    assert again == (a[0], 1) and a[0] < b[0] < reconfig[0]
    assert (a[0], b[0], reconfig[0]) == (1, 2, 3)


def failed_first_attempt(baseline):
    assert cases(baseline, 'failed_first', [(44100, 1)]) == [(2, 0)]


def metadata(baseline):
    for scenario, expected in [('failed_first', (1, 0, 0)), ('nested_free', (0, 1, 1))]:
        with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
            page = Path(cwd) / 'private/tee.stats'
            page.write_bytes(bytes(256))
            page.chmod(0o600)
            start = NOW()
            run(cwd, scenario, baseline=baseline, stats=True)
            packets = drain(rx)
            assert len(packets) == 1 and expect(packets[0], 44100, 1, start, NOW()) == (int(FIXTURE_SESSION), 2, 0)
            s = struct.unpack('<64I', page.read_bytes())
            assert s[:6] == (0x31544554, 0, 6, 31, 0, 0), 'expected tee init metadata'
            assert (s[6], s[7], s[8], s[9], s[10], s[11]) == (2, 2-expected[0], expected[0], expected[1], 0, 1)
            assert (s[12], s[13], s[14]) == (2, 44100, expected[2])
            assert (s[17], s[18], s[19], s[21], s[22], s[24], s[25], s[26]) == (2, 1, 1, 1, 0, 1, 1, 0)
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd:
        p = Path(cwd) / 'private'; p.mkdir(mode=0o700)
        page = p / 'tee.stats'
        page.write_bytes(bytes(256)); page.chmod(0o600)
        run(cwd, 'disabled', baseline=baseline, stats=True, no_snapshot=True)
        assert struct.unpack('<64I', page.read_bytes())[:6] == (0x31544554, 0, 5, 31, 0, 2)
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        p = Path(cwd) / 'private'; page = p / 'tee.stats'; target = p / 'untrusted'
        target.write_bytes(bytes(256)); target.chmod(0o600)
        for kind in ('symlink', 'wrong-size', 'wrong-mode', 'stale', 'hardlink'):
            if kind == 'symlink': page.symlink_to(target)
            elif kind == 'hardlink': os.link(target, page)
            else:
                page.write_bytes(b'x' if kind == 'wrong-size' else (b'x' if kind == 'stale' else b'\0') * 256)
                page.chmod(0o644 if kind == 'wrong-mode' else 0o600)
            before = page.read_bytes()
            run(cwd, 'packet', baseline=baseline, stats=True)
            assert len(drain(rx)) == 1 and page.read_bytes() == before and target.read_bytes() == bytes(256), kind
            page.unlink()

def peer_closed(baseline, suppress=None):
    with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
        start = NOW()
        page = Path(cwd) / 'private/tee.stats'
        page.write_bytes(bytes(256)); page.chmod(0o600)
        case = 'suppression_peer_closed' if suppress else 'peer_closed'
        with subprocess.Popen([str(PROBE), case], cwd=cwd,
                              env=environment(baseline=baseline, stats=True, suppress=suppress),
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as p:
            try:
                assert select.select([p.stdout], [], [], 8)[0]
                assert p.stdout.readline() == b'PAUSE\n'
                got = drain(rx)
                assert len(got) == 1
                expect(got[0], 44100, 1, start, NOW())
                rx.close()
                (Path(cwd) / 'private/pcm.sock').unlink()
                with bind(cwd) as replacement:
                    out, _ = p.communicate(b'x', timeout=8)
                    assert p.returncode == 0 and not out and not drain(replacement)
                    s = struct.unpack('<64I', page.read_bytes())
                    assert s[23] > 0 and s[24:27] == (21, 1, 20)
                    assert s[57] == (21 if suppress else 0)
            finally:
                if p.poll() is None: p.kill()

def contention(baseline):
    a, b = cases(baseline, 'contention', [(44100, 1), (44100, 2)])
    assert a == (b[0], 0) and b[1] == 2

def playback_routes(baseline):
    for route_opt, stats in [('1', True), (None, True), ('01', True), ('1', False)]:
        with tempfile.TemporaryDirectory(dir=BUILD) as cwd, bind(cwd) as rx:
            page = Path(cwd) / 'private/tee.stats'
            page.write_bytes(bytes(256)); page.chmod(0o600)
            env = environment(baseline=baseline, enabled=False, stats=stats)
            if route_opt is not None:
                env['BT_PCM_TEE_PLAYBACK_ROUTE'] = route_opt
            proc = subprocess.run([str(PROBE), 'playback_routes'], cwd=cwd, env=env,
                                  check=True, capture_output=True, timeout=8)
            assert not proc.stdout and not proc.stderr and not drain(rx)
            s = struct.unpack('<64I', page.read_bytes())
            assert s[:42] == ((0x31544554, 0, 1, 31) + (0,) * 38 if stats else (0,) * 42)
            expected = (1, 1, 1, 1, 1, 2, 3, 4, 5, 6, 7, 8, 7, 0) if stats and route_opt == '1' else (0,) * 14
            assert s[42:56] == expected, f'wrong playback counts/readiness: {s[42:56]}'
            assert s[56:] == (0,) * 8

if __name__ == '__main__':
    baseline = '--baseline' in sys.argv
    compile_fixture(baseline)
    if not (set(sys.argv[1:]) - {'--baseline'}):
        names = ('packet', 'rejection', 'lifecycle', 'slow', 'max', 'disabled', 'streams', 'contention', 'peer_closed', 'session', 'failed_first', 'metadata', 'playback_routes', 'suppression')
    else:
        names = [arg for arg in sys.argv[1:] if arg != '--baseline']
    for name in names:
        if name == 'packet': packet(baseline)
        elif name == 'rejection': cases(baseline, name, [(44100, 2), (48000, 3), (44100, 1)])
        elif name == 'lifecycle': cases(baseline, name, [(44100, 1), (44100, 2)])
        elif name == 'slow': slow(baseline)
        elif name == 'max': cases(baseline, name, [(44100, 1024)])
        elif name == 'disabled': disabled(baseline)
        elif name == 'streams': streams(baseline)
        elif name == 'contention': contention(baseline)
        elif name == 'peer_closed': peer_closed(baseline)
        elif name == 'session': provisioned_session(baseline)
        elif name == 'failed_first': failed_first_attempt(baseline)
        elif name == 'metadata': metadata(baseline)
        elif name == 'playback_routes': playback_routes(baseline)
        elif name == 'suppression': suppression(baseline)
        else: raise AssertionError(name)
        print(f'PASS {name}')
