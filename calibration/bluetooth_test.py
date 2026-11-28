#!/usr/bin/env python3
"""End-to-end Bluetooth test. SSH is metadata/level control ONLY, never audio."""
import argparse
import ctypes
import json
import os
import re
import signal
import struct
import tempfile
import threading
import time
from dataclasses import asdict
import numpy as np
import street_live as s
from calibrate import CalError, RATE, PERIOD, tone, quiet_power, measure_capture, power_blocks
from coreaudio_metadata import devices

OUTPUT_UID='02-00-00-00-00-11:output'

def bluetooth_output_uid():
    uid = os.environ.get('STEREO_BT_OUTPUT_UID', '')
    if not re.fullmatch(r'([0-9A-F]{2}-){5}[0-9A-F]{2}:output', uid) or uid.startswith('02-00-00-00-00-'):
        raise CalError('explicit non-example STEREO_BT_OUTPUT_UID required')
    return uid


def test_signal():
    x=tone()*6.0
    if not np.all(np.isfinite(x)) or np.max(np.abs(x))>=.85:
        raise CalError('Bluetooth stimulus exceeds source headroom')
    return x

def select_output(rows, uid=OUTPUT_UID):
    found=[r for r in rows if r.get('uid')==uid and r.get('transport')=='blue']
    if len(found)!=1: raise CalError('old Station Bluetooth output identity not verified')
    row=found[0]
    if abs(row.get('output_volume_1',-1)-row.get('output_volume_2',-2))>0.0001:
        raise CalError('Mac Bluetooth left/right volumes unequal; do not compensate speakers')
    return row

class OutputQueue:
    def __init__(self):
        self.lock=threading.Lock(); self.samples=None; self.pos=0; self.channel=0
        self.done=threading.Event(); self.done.set(); self.error=None; self.frames=0
    def enqueue(self,samples,channel):
        if channel not in (0,1) or not np.all(np.isfinite(samples)) or np.max(np.abs(samples))>.85: raise CalError('unsafe output')
        with self.lock:
            if not self.done.is_set():raise CalError('overlapping stimulus')
            self.samples=np.asarray(samples,dtype=np.float32); self.channel=channel; self.pos=0; self.done.clear()
    def callback(self,out,frames,timing,status):
        out.fill(0); self.frames+=frames
        if status:self.error=str(status)
        with self.lock:
            if self.samples is None:return
            n=min(frames,len(self.samples)-self.pos)
            out[:n,self.channel]=self.samples[self.pos:self.pos+n]; self.pos+=n
            if self.pos==len(self.samples):self.samples=None; self.done.set()

def chain_stats():
    p=s.transport(s.LEFT,s.guard(s.LEFT)+'cat /run/street-bt-pcm-tee/tee.stats /run/street-bt-pcm-tee/bridge.stats','read_chain')
    if len(p.stdout)!=512:raise CalError('unexpected chain statistics length')
    t=struct.unpack('<64I',p.stdout[:256]); b=struct.unpack('<64I',p.stdout[256:])
    if t[0]!=0x31544554 or t[2]!=6 or b[0]!=0x31475242 or b[2]!=5 or b[3]!=48000:
        raise CalError('unexpected chain statistics schema')
    return dict(frames=t[19],sent=t[25],continuity_lost=t[36],tcp_writes=b[20],tcp_write_fail=b[19])

def verify_progress(before,after):
    for k in ('frames','sent','tcp_writes'):
        if ((after[k]-before[k])&0xffffffff)==0:raise CalError('Bluetooth chain not progressing: '+k)
    for k in ('continuity_lost','tcp_write_fail'):
        if after[k]!=before[k]:raise CalError('Bluetooth chain error counter changed: '+k)

class BluetoothSession(s.Session):
    def __init__(self,audit,output,uid,levels):
        super().__init__(audit,levels); self.output=output; self.uid=uid; self.completed_pairs=[]
    def capture_one(self,speaker,gain,expected_raw,zeros=False):
        if zeros:raise CalError('no remote playback probes in Bluetooth test')
        if self.output.error:raise CalError('Mac output stream: '+self.output.error)
        select_output(devices(), self.uid)
        # Wait boundedly for a quiet baseline rather than restarting the sweep.
        for attempt in range(20):
            start=self.ring.mark(); end=self.ring.after(start,RATE*7//10)
            quiet=self.ring.read(start,end)
            try:
                quiet_power(quiet); break
            except CalError as exc:
                if str(exc)!='background not quiet' or attempt==19:raise
                self.note('waiting_for_quiet',attempt=attempt+1)
                time.sleep(.3)
            finally:quiet.fill(0)
        before=chain_stats()
        self.note('bluetooth_stimulus',speaker=speaker.side,output_uid=self.uid,channel=speaker.channel,gain=gain)
        self.output.enqueue(test_signal()*gain,speaker.channel)
        if not self.output.done.wait(8):raise CalError('Mac output deadline')
        end=self.ring.after(self.ring.mark(),6*RATE)
        captured=self.ring.read(start,end)
        try:
            if self.output.error:raise CalError('Mac output stream: '+self.output.error)
            after=chain_stats(); verify_progress(before,after)
            self.note('bluetooth_chain_verified',before=before,after=after)
            blocks=captured[:len(captured)//PERIOD*PERIOD].reshape(-1,PERIOD)
            self.note('level_envelope',speaker=speaker.side,window_seconds=PERIOD/RATE,
                      rms=np.sqrt(power_blocks(blocks)).tolist())
            m=measure_capture(captured)
            self.note('metric',speaker=speaker.side,**asdict(m))
            return m
        finally:captured.fill(0)

    def sweep(self,gains):
        # Inherit volume controls and paired retries, but capture_one is exclusively Mac Bluetooth.
        rows=super().sweep(gains)
        self.completed_pairs=rows
        return rows

def run(args):
    uid=bluetooth_output_uid()
    s.configure_live()
    levels=levels_from(args.min_level)
    sd,mic=s.device_metadata()
    if mic['microphone_authorization']!=3:raise CalError('microphone permission absent')
    target=select_output(devices(), uid)
    outputs=[i for i,d in enumerate(sd.query_devices()) if d['name']==target['name'] and d['max_output_channels']==2 and sd.query_hostapis(d['hostapi'])['name']=='Core Audio']
    if len(outputs)!=1:raise CalError('ambiguous PortAudio Bluetooth output')
    out_index=outputs[0]
    sd.check_output_settings(device=out_index,channels=2,dtype='float32',samplerate=RATE)
    with tempfile.NamedTemporaryFile(mode='w',prefix='bluetooth-live-',suffix='.jsonl',dir='.',delete=False) as audit:
        print('Audit: '+audit.name,flush=True)
        output=OutputQueue(); session=BluetoothSession(audit,output,uid,levels)
        session.note('route_contract',source='Mac CoreAudio Bluetooth A2DP',output=target,input=mic,
                     remote_audio_playback=False,pcm_saved=False)
        result=dict(status='failed',deployed=False,source='Mac Bluetooth full stereo chain',
                    stimulus_gain=6.0,stimulus_peak=float(np.max(np.abs(test_signal()))),pairs=[])
        try:
            for speaker in s.SPEAKERS:session.preflight(speaker)
            before=chain_stats()
            with sd.InputStream(device=mic['selected_index'],samplerate=RATE,channels=1,dtype='float32',blocksize=480,callback=session.ring.callback):
                with sd.OutputStream(device=out_index,samplerate=RATE,channels=2,dtype='float32',blocksize=0,latency='high',callback=output.callback) as stream:
                    lib=ctypes.CDLL(sd._libname)
                    fn=lib.PaMacCore_GetStreamOutputDevice; fn.argtypes=[ctypes.c_void_p]; fn.restype=ctypes.c_uint32
                    actual_id=fn(int(sd._ffi.cast('uintptr_t',stream._ptr)))
                    if actual_id!=target['id']:raise CalError('opened CoreAudio device differs from pinned Bluetooth device')
                    # Keep ONE output stream alive through every left/right trial.
                    session.ring.after(session.ring.mark(),RATE*4)
                    if output.error:raise CalError('Mac output startup: '+output.error)
                    after=chain_stats();verify_progress(before,after)
                    session.note('actual_output_verified',coreaudio_id=actual_id,uid=uid,
                                 output_latency=stream.latency,before=before,after=after)
                    print('VERIFIED: Mac Bluetooth output -> tee -> bridge; built-in Mac microphone',flush=True)
                    if args.pilot:
                        rows={sp.side:asdict(session.capture_one(sp,1.,session.snapshots[sp].mixer.raw)) for sp in s.SPEAKERS}
                        result.update(status='bluetooth_pilot_complete',metrics=rows)
                    else:
                        rows=session.sweep((1.,1.))
                        result.update(status='bluetooth_baseline_complete',pairs=[asdict(p) for p in rows])
            result['output_frames']=output.frames
        except (CalError,KeyboardInterrupt,sd.PortAudioError,OSError) as exc:
            result['reason']=str(exc) or 'interrupted'
            session.note('test_stopped',reason=result['reason'])
        finally:
            session.ring.clear()
            session.restore()
            session.note('test_closed',status=result['status'])
        if args.report:
            with open(args.report,'x',encoding='utf-8') as f:json.dump(result,f,ensure_ascii=False,indent=2,allow_nan=False)
            os.chmod(args.report,0o600)
        print(json.dumps(result,ensure_ascii=False,indent=2,allow_nan=False),flush=True)
        return 0 if result['status'].endswith('complete') else 4

def levels_from(min_level):
    if min_level not in s.LEVELS:
        raise CalError('unsupported minimum level')
    return tuple(level for level in s.LEVELS if level >= min_level)


def cli(argv=None):
    p=argparse.ArgumentParser()
    p.add_argument('--live',action='store_true')
    p.add_argument('--pilot',action='store_true')
    p.add_argument('--report')
    p.add_argument('--min-level',type=int,choices=s.LEVELS,default=None)
    a=p.parse_args(argv)
    if not a.live:p.error('explicit --live is required')
    if a.pilot and a.min_level is not None:p.error('--min-level does not apply to --pilot')
    if a.min_level is None:a.min_level=s.LEVELS[0]
    previous=signal.signal(signal.SIGTERM,lambda *_: (_ for _ in ()).throw(KeyboardInterrupt()))
    try:
        return run(a)
    except CalError as exc:
        p.exit(4, f'{exc}\n')
    finally:
        signal.signal(signal.SIGTERM,previous)


if __name__=='__main__':
    raise SystemExit(cli())
