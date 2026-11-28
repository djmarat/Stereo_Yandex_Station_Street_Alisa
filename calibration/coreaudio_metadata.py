"""Read-only CoreAudio identity/volume metadata; never opens audio."""
import ctypes as C

def four(s): return int.from_bytes(s.encode('ascii'),'big')
class Address(C.Structure):
    _fields_=[('selector',C.c_uint32),('scope',C.c_uint32),('element',C.c_uint32)]

def devices():
    ca=C.CDLL('/System/Library/Frameworks/CoreAudio.framework/CoreAudio')
    cf=C.CDLL('/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation')
    cf.CFStringGetCString.argtypes=[C.c_void_p,C.c_void_p,C.c_long,C.c_uint32]
    cf.CFStringGetCString.restype=C.c_bool
    def get(obj,selector,typ,scope='glob',element=0):
        a=Address(four(selector),four(scope),element); v=typ(); size=C.c_uint32(C.sizeof(v))
        rc=ca.AudioObjectGetPropertyData(obj,C.byref(a),0,None,C.byref(size),C.byref(v))
        return v if rc==0 else None
    def text(obj,sel):
        p=get(obj,sel,C.c_void_p)
        if not p or not p.value:return None
        b=C.create_string_buffer(1024)
        return b.value.decode() if cf.CFStringGetCString(p,b,len(b),0x08000100) else None
    a=Address(four('dev#'),four('glob'),0); size=C.c_uint32()
    if ca.AudioObjectGetPropertyDataSize(1,C.byref(a),0,None,C.byref(size)):raise RuntimeError('CoreAudio enumeration failed')
    ids=(C.c_uint32*(size.value//4))()
    if ca.AudioObjectGetPropertyData(1,C.byref(a),0,None,C.byref(size),ids):raise RuntimeError('CoreAudio read failed')
    out=[]
    for obj in ids:
        row={'id':obj,'name':text(obj,'lnam'),'uid':text(obj,'uid ')}
        t=get(obj,'tran',C.c_uint32)
        row['transport']=t.value.to_bytes(4,'big').decode('ascii','replace') if t else None
        for e in (0,1,2):
            v=get(obj,'volm',C.c_float,'outp',e)
            if v is not None:row[f'output_volume_{e}']=v.value
        v=get(obj,'span',C.c_float,'outp',0)
        if v is not None:row['stereo_pan']=v.value
        out.append(row)
    return out
if __name__=='__main__':
    import json
    print(json.dumps(devices(),ensure_ascii=False,indent=2))
