"""Synthetic audio only. Actual Unix and loopback TCP sockets."""
import contextlib
import errno
import os
from pathlib import Path
import signal
import socket
import struct
import subprocess
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parent
BIN = Path(os.environ.get('BRIDGE_TEST_BIN', ROOT / 'build/pcm-bridge-test')).resolve()
PARTIAL_BIN = ROOT / 'build/pcm-bridge-test-partial'
HDR = struct.Struct('<4sHHIHHIQQQQ')
PATH = 'runtime/pcm.sock'
A = bytes.fromhex('3412ba98')
B = bytes.fromhex('4321abcd')


def source_ns():
    return time.clock_gettime_ns(time.CLOCK_MONOTONIC)


def packet(first=0, pcm=A, **changes):
    fields = dict(magic=b'BTPC', version=1, header=52, rate=44100, channels=2,
                  fmt=2, frames=len(pcm)//4, stamp=source_ns(),
                  session=7, generation=3, first=first)
    fields.update(changes)
    return HDR.pack(*fields.values()) + pcm


def wait_for(check, timeout=2):
    deadline = time.monotonic() + timeout
    while not check():
        assert time.monotonic() < deadline, 'condition not reached'
        time.sleep(.001)


def exact(s, n):
    data = b''
    while len(data) < n:
        block = s.recv(n-len(data))
        if not block:
            raise AssertionError('TCP EOF before expected bytes')
        data += block
    return data


@contextlib.contextmanager
def workspace():
    old = os.getcwd()
    with tempfile.TemporaryDirectory(prefix='case-', dir=ROOT / 'build') as d:
        os.chdir(d)
        try:
            yield
        finally:
            os.chdir(old)


class Bridge(unittest.TestCase):
    def enterContext(self, cm):
        value = cm.__enter__()
        self.addCleanup(cm.__exit__, None, None, None)
        return value

    def setUp(self):
        self.enterContext(workspace())
        self.server = self.enterContext(socket.socket())
        self.server.bind(('127.0.0.1', 0))
        self.server.listen()
        self.server.settimeout(2)
        self.sender = self.enterContext(socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM))
        self.port = self.server.getsockname()[1]

    def start(self, rate=44100, session=7, generation=3, binary=BIN, owned_dir=True, stats=False,
              generations=None):
        self.assertTrue(binary.exists(), 'bridge test executable does not exist')
        env = dict(os.environ, BT_PCM_BRIDGE_STATS='1' if stats else '0')
        env.pop('BT_PCM_BRIDGE_GENERATIONS', None)
        if generations is not None:
            env['BT_PCM_BRIDGE_GENERATIONS'] = generations
        p = subprocess.Popen([binary, str(rate), str(self.port), str(session), str(generation)],
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
        self.addCleanup(self.finish, p, owned_dir)
        return p

    def finish(self, p, owned_dir=True):
        if p.poll() is None:
            p.send_signal(signal.SIGTERM)
        try:
            out, err = p.communicate(timeout=2)
        except subprocess.TimeoutExpired:
            p.kill()
            p.communicate()
            raise
        self.assertEqual((p.returncode, out, err), (0, b'', b''))
        self.assertFalse(Path(PATH).exists())
        self.assertEqual(Path('runtime').exists(), not owned_dir)

    def accepted(self, server=None):
        s, addr = (server or self.server).accept()
        self.assertEqual(addr[0], '127.0.0.1')
        s.settimeout(2)
        return self.enterContext(s)

    def put(self, *args, **kwargs):
        data = packet(*args, **kwargs)
        self.assertEqual(self.sender.sendto(data, PATH), len(data))

    def test_exact_pcm_and_private_cleanup(self):
        self.start()
        wait_for(lambda: Path(PATH).is_socket())
        self.assertEqual(os.stat('runtime').st_mode & 0o777, 0o700)
        self.assertEqual(os.stat(PATH).st_mode & 0o777, 0o600)
        self.put(125, A+B)
        conn = self.accepted()
        self.assertEqual(exact(conn, 8), A+B)

    def test_metadata_counts_reasons_and_never_adopts_generation(self):
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)
        p = self.start(generation=1, owned_dir=False, stats=True)
        wait_for(lambda: Path(PATH).is_socket())
        self.sender.sendto(b'nop', PATH)
        self.put(generation=2)
        self.put(session=8, generation=1)
        self.put(rate=48000, generation=1)
        self.put(1, A+B, generation=1)
        self.assertEqual(exact(self.accepted(), 8), A+B)
        self.finish(p, False)
        s = struct.unpack('<64I', page.read_bytes())
        self.assertEqual(s[:15], (0x31475242, 0, 5, 44100, 1, 5, 0, 1, 1, 1, 0, 0, 0, 1, 0))
        self.assertEqual(s[15:22], (1, 1, 1, 0, 0, 1, 8))
        self.assertFalse(any(s[24:]), 'only fixed numeric fields may be written')

    def test_generation_transition_restarts_active_tcp_without_old_continuity(self):
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)

        def stats():
            return struct.unpack('<64I', page.read_bytes())

        p = self.start(generation=1, owned_dir=False, stats=True, generations='1')
        wait_for(lambda: Path(PATH).is_socket())
        self.put(700, A, generation=1)
        old = self.accepted()
        self.assertEqual(exact(old, 4), A)
        # Queue two new-generation packets before the bridge can close the
        # old TCP stream. Its old cutover must not poison either packet.
        p.send_signal(signal.SIGSTOP)
        self.assertTrue(os.WIFSTOPPED(os.waitpid(p.pid, os.WUNTRACED)[1]))
        try:
            self.put(0, B, generation=2)
            self.put(1, A, generation=2)
        finally:
            p.send_signal(signal.SIGCONT)
        old.settimeout(.085)  # distinguish transition reset from 120 ms idle
        self.assert_reset(old)
        current = self.accepted()
        self.assertEqual(exact(current, 8), B+A)
        self.put(2, B, generation=1)  # delayed, otherwise eligible
        self.put(2, A, generation=2)
        self.assertEqual(exact(current, 4), A)
        self.put(5000, A+B, generation=4)  # skipped generation and prefix
        current.settimeout(.085)
        self.assert_reset(current)
        self.assertEqual(exact(self.accepted(), 8), A+B)
        wait_for(lambda: stats()[20] == 5)
        s = stats()
        self.assertEqual((s[4], s[9], s[21], s[22], s[24], s[49], s[50]),
                         (4, 1, 24, 2, 0, 2, 1))

    def test_generation_candidates_cannot_poison_current_stream(self):
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)
        self.start(owned_dir=False, stats=True, generations='1')
        wait_for(lambda: Path(PATH).is_socket())
        self.put(100)
        old = self.accepted()
        self.assertEqual(exact(old, 4), A)
        bad = (dict(generation=0), dict(generation=2), dict(generation=0x1000000),
               dict(generation=2**64-1), dict(generation=50, version=2),
               dict(generation=50, frames=2), dict(generation=50, rate=48000),
               dict(generation=50, session=8), dict(generation=50, stamp=source_ns()+10**9),
               dict(generation=50, stamp=source_ns()-10**9))
        for overrides in bad:
            self.put(101, B, **overrides)
        self.put(101)
        self.assertEqual(exact(old, 4), A)
        s = struct.unpack('<64I', page.read_bytes())
        self.assertEqual((s[4], s[7:12], s[13], s[22], s[49]),
                         (3, (1, 1, 4, 1, 2), 1, 0, 0))
        self.put(0, A+B, generation=0xffffff)
        self.assertEqual(exact(self.accepted(), 8), A+B)
        s = struct.unpack('<64I', page.read_bytes())
        self.assertEqual((s[4], s[49], s[50]), (0xffffff, 1, 1))

    def test_malformed_and_foreign_never_reach_tcp(self):
        self.start()
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0)
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        bad = [b'', b'BTPC', packet(1, B)[:-1], packet(1, B)+b'x',
               packet(1, B*1024)+b'x']  # valid maximum prefix, actually truncated
        for overrides in (dict(magic=b'nope'), dict(version=2), dict(header=50),
                          dict(rate=32000), dict(channels=1), dict(fmt=3),
                          dict(frames=0), dict(frames=1025), dict(session=0),
                          dict(session=8), dict(generation=0), dict(generation=4),
                          dict(generation=0x1000000)):
            bad.append(packet(1, B, **overrides))
        bad += [packet(0xffffffffff, B), packet(0xffffffffffffffff, B)]
        self.sender.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 16384)
        for d in bad:
            self.assertEqual(self.sender.sendto(d, PATH), len(d))
        self.put(1)
        self.assertEqual(exact(conn, 4), A)
        self.put(2, A*1024)
        self.assertEqual(exact(conn, 4096), A*1024)

    def test_continuity_and_gap_up_to_20ms(self):
        self.check_continuity(44100)

    def test_48000_fixed_rate_and_gap_boundary(self):
        self.check_continuity(48000)

    def check_continuity(self, rate):
        self.start(rate)
        wait_for(lambda: Path(PATH).is_socket())
        stamp = source_ns()
        self.put(100, A+B, rate=rate, stamp=stamp)
        conn = self.accepted()
        self.assertEqual(exact(conn, 8), A+B)
        self.put(100, B, rate=rate)  # duplicate
        self.put(101, B*2, rate=rate)  # overlap
        self.put(102, B, rate=rate, stamp=stamp-1)  # regressed clock
        self.put(102, B, rate=rate, stamp=source_ns()+1_000_000_000)
        self.put(102 + rate//50, A, rate=rate)
        self.assertEqual(exact(conn, (rate//50)*4+4), bytes((rate//50)*4)+A)
        self.put(103 + rate//50, B, rate=rate)
        self.assertEqual(exact(conn, 4), B)

    def assert_reset(self, conn):
        try:
            self.assertEqual(conn.recv(4096), b'', 'unexpected PCM before reset')
        except ConnectionResetError:
            pass

    def begin_stream(self):
        p = self.start()
        wait_for(lambda: Path(PATH).is_socket())
        self.put()
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        return p, conn

    def test_large_gap_resets_and_drops_already_queued_packets(self):
        p, conn = self.begin_stream()
        p.send_signal(signal.SIGSTOP)
        self.assertTrue(os.WIFSTOPPED(os.waitpid(p.pid, os.WUNTRACED)[1]))
        try:
            self.put(884, B)  # 883 missing at 44.1 kHz: >20 ms
            self.put(885, B)  # in the Unix queue before reset
        finally:
            p.send_signal(signal.SIGCONT)
        self.assert_reset(conn)
        time.sleep(.010)
        self.put(884, B)  # never replay the trigger's position
        self.put(886, A)
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_changed_rate_resets_without_mixing(self):
        _, conn = self.begin_stream()
        self.put(1, B, rate=48000)
        self.assert_reset(conn)
        time.sleep(.010)
        self.put(2, B, rate=48000)
        time.sleep(.010)
        self.put(3, A)
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_padding_that_would_exceed_source_age_budget_resets(self):
        _, conn = self.begin_stream()
        stamp = source_ns()
        while source_ns() - stamp < 48_000_000:
            pass
        self.put(1 + 882, B, stamp=stamp)
        self.assert_reset(conn)
        time.sleep(.010)
        self.put(884, A)
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_stale_input_and_idle_reset(self):
        self.start()
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0, B, stamp=source_ns()-200_000_000)
        self.put(1, A)
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        stamp = source_ns()
        time.sleep(.075)
        self.put(2, B, stamp=stamp)
        self.assert_reset(conn)
        time.sleep(.010)
        self.put(3, A)
        conn2 = self.accepted()
        self.assertEqual(exact(conn2, 4), A)
        self.assert_reset(conn2)  # no source traffic at all
        time.sleep(.010)
        self.put(4, B)
        self.assertEqual(exact(self.accepted(), 4), B)

    def test_downstream_fin_and_refusal_do_not_replay(self):
        _, conn = self.begin_stream()
        conn.shutdown(socket.SHUT_WR)  # upstream protocol is exclusively write-only
        conn.settimeout(.080)  # shorter than the source-idle timer
        self.assert_reset(conn)
        self.server.close()
        self.put(1, B)
        time.sleep(.015)
        with socket.socket() as resumed:
            resumed.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            resumed.bind(('127.0.0.1', self.port))
            resumed.listen()
            resumed.settimeout(2)
            self.put(1, B)
            self.put(2, A)
            self.assertEqual(exact(self.accepted(resumed), 4), A)

    def test_receiver_stall_triggers_bounded_tcp_reset(self):
        self.server.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)
        self.start(owned_dir=False, stats=True)
        wait_for(lambda: Path(PATH).is_socket())
        self.put()
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        # Set on the accepted socket: Darwin can replace the listener's size.
        conn.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
        self.sender.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 16384)
        self.sender.setblocking(False)
        def stats():
            return struct.unpack('<64I', page.read_bytes())
        next_pos = 1
        submitted = 1
        for _ in range(100):
            if stats()[27]:
                break
            try:
                self.put(next_pos, B*1024)
            except OSError as ex:
                if ex.errno not in (errno.ENOBUFS, errno.EAGAIN):
                    raise
            else:
                submitted += 1
                next_pos += 1024
            time.sleep(.003)
        else:
            self.fail(f'nonreading TCP peer did not trigger EAGAIN: {stats()[15:49]}')
        wait_for(lambda: stats()[43] == 1 and stats()[22] == 1 and stats()[5] == submitted,
                 timeout=.5)
        # A prefix was already delivered to the old TCP stream; no guarantee of rollback.
        old = b''
        conn.setblocking(False)
        try:
            while True:
                block = conn.recv(4096)
                if not block:
                    break
                old += block
        except (BlockingIOError, ConnectionResetError):
            pass
        self.assertEqual(old, (B*((len(old)+3)//4))[:len(old)])
        self.put(next_pos, A)
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_positive_partial_send_completes_only_unsent_suffix(self):
        self.start(binary=PARTIAL_BIN)
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0, A+B+A)
        conn = self.accepted()
        self.assertEqual(exact(conn, 12), A+B+A)
        self.put(3, B)
        self.assertEqual(exact(conn, 4), B)

    def test_partial_write_crossing_padding_completes_only_unsent_payload(self):
        self.start(binary=PARTIAL_BIN)
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0, A)
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        self.put(3, B+A)
        self.assertEqual(exact(conn, 16), bytes(8)+B+A)

    def test_brief_write_backpressure_keeps_connection(self):
        self.start(binary=PARTIAL_BIN)
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0, A)
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        self.put(1, B+A+B+A)
        self.assertEqual(exact(conn, 16), B+A+B+A)
        self.put(5, B)
        self.assertEqual(exact(conn, 4), B)

    def test_brief_gap_write_backpressure_keeps_connection(self):
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)
        self.start(binary=PARTIAL_BIN, owned_dir=False, stats=True)
        wait_for(lambda: Path(PATH).is_socket())
        self.put(0, A*5)  # fixture opener arms pressure for the next gapped packet
        conn = self.accepted()
        self.assertEqual(exact(conn, 20), A*5)
        self.put(7, B)  # positions 5 and 6 must become silence

        def stats():
            return struct.unpack('<64I', page.read_bytes())

        wait_for(lambda: stats()[19] or stats()[42])
        s = stats()
        self.assertEqual((s[19], s[27], s[42]), (0, 1, 1),
                         f'gap write failed before pending retry: gap poll timeouts={s[32]}')
        self.assertEqual(exact(conn, 12), bytes(8)+B)
        self.put(8, A)
        self.assertEqual(exact(conn, 4), A)

    def test_positive_partial_send_resets_without_retry(self):
        # Revised contract: ONLY the unsent suffix may be tried before an absolute
        # deadline. If it stalls, abort without restarting the packet anywhere.
        Path('runtime').mkdir(mode=0o700)
        page = Path('runtime/bridge.stats')
        page.write_bytes(bytes(256)); page.chmod(0o600)
        self.start(binary=PARTIAL_BIN, owned_dir=False, stats=True)
        wait_for(lambda: Path(PATH).is_socket())
        self.put()
        conn = self.accepted()
        self.assertEqual(exact(conn, 4), A)
        stamp = source_ns()
        self.put(1, B+B, stamp=stamp)  # 3-byte prefix, then unwritable until deadline
        observed = b''
        try:
            while len(observed) <= 3:
                block = conn.recv(8)
                if not block:
                    break
                observed += block
        except ConnectionResetError:
            pass
        self.assertLessEqual(len(observed), 3)
        self.assertGreaterEqual(source_ns() - stamp, 25_000_000)
        self.assertLess(source_ns() - stamp, 150_000_000)
        self.assertEqual(observed, B[:len(observed)])
        time.sleep(.010)
        self.put(1, B+B)
        self.put(3, A)
        self.assertEqual(exact(self.accepted(), 4), A)
        s = struct.unpack('<64I', page.read_bytes())
        self.assertEqual((s[19], s[27], s[28], s[30], s[43]), (1, 1, 1, 0, 1))

    def test_packet_stamped_before_start_does_not_advance_position(self):
        stamp = source_ns()
        self.start()
        wait_for(lambda: Path(PATH).is_socket())
        self.assertLess(source_ns()-stamp, 60_000_000,
                        'test setup exceeded age budget; re-run on an idle host')
        self.put(2, B, stamp=stamp)
        self.put(1, A)
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_preprovisioned_directory_survives_receiver(self):
        Path('runtime').mkdir(mode=0o700)
        self.start(owned_dir=False)
        wait_for(lambda: Path(PATH).is_socket())
        self.put()
        self.assertEqual(exact(self.accepted(), 4), A)

    def test_unsafe_directory_and_existing_socket_fail_closed(self):
        def refused():
            r = subprocess.run([BIN, '44100', str(self.port), '7', '3'],
                               capture_output=True, timeout=2)
            self.assertEqual((r.returncode, r.stdout, r.stderr), (1, b'', b''))

        Path('outside').mkdir(mode=0o700)
        Path('runtime').symlink_to('outside', target_is_directory=True)
        refused()
        self.assertFalse(Path('outside/pcm.sock').exists())
        Path('runtime').unlink()
        Path('runtime').mkdir(mode=0o755)
        Path('runtime').chmod(0o755)
        refused()
        Path('runtime').chmod(0o700)
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as other:
            other.bind(PATH)
            os.chmod(PATH, 0o600)
            refused()
            self.put(0, B)
            other.settimeout(1)
            self.assertEqual(other.recv(4096)[52:], B)

    def test_only_explicit_restart_selects_new_session_and_generation(self):
        p, conn = self.begin_stream()
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as old:
            old.connect(PATH)
            self.finish(p)
            self.assert_reset(conn)
            q = self.start(session=9, generation=4)
            wait_for(lambda: Path(PATH).is_socket())
            with self.assertRaises(OSError):
                old.send(packet(0, B, session=9, generation=4))
            self.put(0, B, generation=4)
            self.put(0, B, session=9)
            self.put(0, A, session=9, generation=4)
            self.assertEqual(exact(self.accepted(), 4), A)
            self.finish(q)


if __name__ == '__main__':
    unittest.main(verbosity=2)
