"""Synthetic-only native integration with two loopback file-renderer clients."""
import os
from pathlib import Path
import resource
import socket
import struct
import subprocess
import time

from test_bridge import BIN, PATH, ROOT, packet, wait_for, workspace

SNAP = Path(os.environ['SNAPCAST_BIN_DIR']).resolve() if 'SNAPCAST_BIN_DIR' in os.environ else None
if SNAP is None or not all((SNAP / name).is_file() and os.access(SNAP / name, os.X_OK) for name in ('snapserver', 'snapclient')):
    raise SystemExit('set SNAPCAST_BIN_DIR to a directory with host snapserver and snapclient')
PAIRS = ((1234, -2345), (-3456, 4567))
LABELS = ('synthetic-client-A', 'synthetic-client-B')


def main():
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    with workspace():
        run()


def run():
    with socket.socket() as a, socket.socket() as b:
        for s in (a, b):
            s.bind(('127.0.0.1', 0))
        source, streaming = (s.getsockname()[1] for s in (a, b))
    state = Path.cwd()
    Path('server.conf').write_text(f'''[server]
datadir = {state}
mdns_enabled = false
threads = 0
[http]
enabled = false
[tcp-control]
enabled = false
[tcp-streaming]
enabled = true
bind_to_address = 127.0.0.1
port = {streaming}
[stream]
source = tcp://127.0.0.1:{source}?name=synthetic&mode=server&codec=pcm&sampleformat=44100:16:2&chunk_ms=20
buffer = 400
''')
    procs = []
    env = dict(os.environ, HOME=str(state), XDG_CONFIG_HOME=str(state))

    def start(name, args):
        with Path(f'{name}.log').open('wb') as log:
            proc = subprocess.Popen(args, env=env, stdout=log, stderr=subprocess.STDOUT)
        procs.append(proc)

    def healthy():
        assert all(p.poll() is None for p in procs), 'an integration process exited'

    try:
        start('server', [SNAP / 'snapserver', '-c', 'server.conf'])
        start('bridge', [BIN, '44100', str(source), '7', '3'])
        wait_for(lambda: Path(PATH).is_socket())
        for label in LABELS:
            start(label, [SNAP / 'snapclient', f'tcp://127.0.0.1:{streaming}', '--hostID', label,
                          f'--player=file:filename={state / label}.synthetic.raw', '--mixer=none'])
        position = 0
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as sender:
            sender.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 16384)
            sender.connect(PATH)  # match the tee's one-time connect and sendmsg
            for phase, pair in enumerate(PAIRS):
                pcm = struct.pack('<hh', *pair) * 882
                if phase:
                    # One >20 ms gap resets TCP. Snapcast re-arms accept after 100 ms.
                    position += 883
                    assert sender.send(packet(position, pcm)) == len(pcm) + 52
                    position += 882
                    time.sleep(.25)
                t0 = time.monotonic()
                for i in range(150):
                    healthy()
                    d = packet(position, pcm)
                    assert sender.send(d) == len(d)
                    position += 882
                    # Fixture clocks PCM at source cadence. Avoid Python sleep
                    # coalescing into 80 ms bursts on background macOS runners.
                    target = t0 + (i+1) * .020
                    while time.monotonic() < target:
                        pass
        server_log = Path('server.log').read_text(errors='replace')
        assert 'Connection reset' in server_log, 'Snapserver did not observe abort/reconnect'
        assert Path('bridge.log').stat().st_size == 0
        for label in LABELS:
            assert label in server_log, f'Snapserver did not identify {label}'
            samples = Path(f'{label}.synthetic.raw').read_bytes()
            assert len(samples) % 4 == 0
            counts = [0, 0]
            for frame in struct.iter_unpack('<hh', samples):
                if frame != (0, 0):  # renderer may insert silence around startup/reset
                    index = PAIRS.index(frame)  # no altered/torn/nonfixture frames
                    assert not (index == 0 and counts[1]), 'old phase replayed'
                    counts[index] += 1
            assert min(counts) >= 22050, (label, counts)
            print(f'{label}: {counts[0]} pre-reset and {counts[1]} post-reset exact stereo frames')
    except BaseException:
        for log in sorted(Path.cwd().glob('*.log')):
            print(f'--- {log.name} ---\n{log.read_text(errors="replace")[-5000:]}')
        raise
    finally:
        for proc in reversed(procs):
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=2)
    assert not Path(PATH).exists(), 'bridge socket not cleaned up'


if __name__ == '__main__':
    main()
