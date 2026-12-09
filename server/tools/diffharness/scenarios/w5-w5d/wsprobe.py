#!/usr/bin/env python3
# wsprobe.py PORT: raw websocket probes against one server; prints a normalized transcript
import socket, sys, json, re, os, base64, struct, time, urllib.request, hashlib
PORT=int(sys.argv[1]); HOST='127.0.0.1'; ORIGIN=f'http://127.0.0.1:{PORT}'
out=[]
def P(*a): out.append(' '.join(str(x) for x in a))

def http(method,path,body=None,headers=None):
    h={'Origin':ORIGIN} if headers is None else headers
    data=json.dumps(body).encode() if body is not None else None
    if data is not None: h=dict(h,**{'Content-Type':'application/json'})
    req=urllib.request.Request(f'http://{HOST}:{PORT}{path}',data=data,method=method,headers=h)
    try:
        r=urllib.request.urlopen(req); return r.status,dict(r.headers),json.loads(r.read() or b'null')
    except urllib.error.HTTPError as e:
        return e.code,dict(e.headers),e.read()

# native login (no Origin): token in body; browser login: cookie
st,hd,b=http('POST','/api/v1/auth/login',{'email':'test@example.com','password':'password'},headers={})
TOKEN=b.get('session_token') or b.get('token') or b.get('session_token') or b.get('access_token')
st,hd,b2=http('POST','/api/v1/auth/login',{'email':'test@example.com','password':'password'})
COOKIE={k.lower():v for k,v in hd.items()}.get('set-cookie','').split(';')[0] if hd else ''
if not TOKEN and isinstance(b,dict): print('login keys',list(b.keys()),file=sys.stderr)
AUTH={'Authorization':'Bearer '+str(TOKEN)}
st,_,ws=http('GET','/api/v1/workspaces',headers=AUTH); WS=(ws.get('workspaces',ws) if isinstance(ws,dict) else ws)[0]['id']
print('WS',WS,file=sys.stderr)
st,_,pg=http('POST',f'/api/v1/workspaces/{WS}/pages',{'title':'ws probe','kind':'page'},headers=dict(AUTH,Origin=ORIGIN))
print('page',st,str(pg)[:200],file=sys.stderr)
PAGE=pg['id'] if 'id' in pg else pg['page']['id']
st,_,pr=http('GET',f'/api/v1/workspaces/{WS}/projects',headers=AUTH); PROJ=pr['items'][0]['id']
st,_,sts=http('GET',f'/api/v1/workspaces/{WS}/projects/{PROJ}/statuses',headers=AUTH)
print('statuses',st,str(sts)[:150],file=sys.stderr)
STATUS=(sts['items'] if isinstance(sts,dict) else sts)[0]['id']
st,_,tk=http('POST',f'/api/v1/workspaces/{WS}/tasks',{'project_id':PROJ,'status_id':STATUS,'title':'ws probe task'},headers=dict(AUTH,Origin=ORIGIN))
print('task',st,str(tk)[:200],file=sys.stderr)
TASK=tk['id'] if 'id' in tk else tk['task']['id']
def ticket(kind,id,hdrs=AUTH):
    st,_,b=http('POST','/api/v1/auth/socket-ticket',{'kind':kind,'id':id},headers=dict(hdrs,Origin=ORIGIN)); return b['ticket'] if isinstance(b,dict) and 'ticket' in b else None

def norm(s):
    s=re.sub(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}','<uuid>',s)
    s=re.sub(r'\b\d{13}\b','<ms>',s)
    s=re.sub(r'[A-Za-z0-9_\-\.]{40,}','<tok>',s)
    s=re.sub(r'ticket=[^&\s"]+','ticket=<t>',s)
    return s

def frame(op,payload=b'',mask=True,fin=True,rsv=0):
    b0=(0x80 if fin else 0)|(rsv<<4)|op; n=len(payload)
    mb=0x80 if mask else 0
    if n<126: h=struct.pack('!BB',b0,mb|n)
    elif n<65536: h=struct.pack('!BBH',b0,mb|126,n)
    else: h=struct.pack('!BBQ',b0,mb|127,n)
    if mask:
        k=os.urandom(4); return h+k+bytes(c^k[i%4] for i,c in enumerate(payload))
    return h+payload

def read_exact(s,n):
    d=b''
    while len(d)<n:
        c=s.recv(n-len(d))
        if not c: raise EOFError
        d+=c
    return d
def read_frame(s):
    b0,b1=read_exact(s,2); op=b0&15; n=b1&127
    if n==126: n=struct.unpack('!H',read_exact(s,2))[0]
    elif n==127: n=struct.unpack('!Q',read_exact(s,8))[0]
    return b0>>7,(b0>>4)&7,op,read_exact(s,n)

def describe(op,payload):
    if op==8:
        if len(payload)>=2: return f'CLOSE {struct.unpack("!H",payload[:2])[0]} {payload[2:].decode(errors="replace")!r}'
        return 'CLOSE (empty)'
    if op==1: return 'TEXT '+norm(payload.decode(errors='replace'))[:300]
    if op==2: return f'BIN len={len(payload)} first={payload[:2].hex()}'
    if op==9: return f'PING {payload!r}'
    if op==10: return f'PONG {payload!r}'
    return f'OP{op} len={len(payload)}'

def probe(name,path,method='GET',headers=None,upgrade=True,version='13',key=True,protocols=None,ext=None,after=None,frames=1,wait=0.8,origin=True,raw_headers=None):
    P(f'--- {name}')
    s=socket.create_connection((HOST,PORT),timeout=3)
    h=[f'{method} {path} HTTP/1.1',f'Host: {HOST}:{PORT}']
    if upgrade: h+=['Connection: Upgrade','Upgrade: websocket']
    if version: h.append(f'Sec-WebSocket-Version: {version}')
    k=base64.b64encode(os.urandom(16)).decode()
    if key: h.append(f'Sec-WebSocket-Key: {k}')
    if protocols: h.append(f'Sec-WebSocket-Protocol: {protocols}')
    if ext: h.append(f'Sec-WebSocket-Extensions: {ext}')
    if origin: h.append(f'Origin: {origin if isinstance(origin,str) else ORIGIN}')
    for kk,v in (headers or {}).items(): h.append(f'{kk}: {v}')
    s.sendall(('\r\n'.join(h)+'\r\n\r\n').encode())
    buf=b''
    try:
        while b'\r\n\r\n' not in buf:
            c=s.recv(4096)
            if not c: break
            buf+=c
    except socket.timeout: pass
    head,_,rest=buf.partition(b'\r\n\r\n')
    lines=head.decode(errors='replace').split('\r\n')
    P('status:',lines[0] if lines[0] else '(none)')
    hs=sorted(l.lower() for l in lines[1:] if l and not l.lower().startswith(('date:','sec-websocket-accept:')))
    for l in hs: P('  hdr',norm(re.sub(r'content-length: \d+',lambda m:m.group(0),l)))
    if any(l.lower().startswith('sec-websocket-accept:') for l in lines[1:]):
        acc=[l for l in lines[1:] if l.lower().startswith('sec-websocket-accept:')][0].split(':',1)[1].strip()
        exp=base64.b64encode(hashlib.sha1((k+'258EAFA5-E914-47DA-95CA-C5AB0DC85B11').encode()).digest()).decode()
        P('  accept ok' if acc==exp else '  accept WRONG')
    if lines[0].split(' ')[1:2]!=['101']:
        # body
        s.settimeout(0.5)
        try:
            while True:
                c=s.recv(4096)
                if not c: break
                rest+=c
        except Exception: pass
        P('  body:',norm(rest.decode(errors='replace'))[:200])
        s.close(); return
    s.settimeout(wait)
    pending=rest
    def nextframe():
        nonlocal pending
        class R:
            def recv(self,n):
                nonlocal pending
                if pending:
                    d,pending=pending[:n],pending[n:]; return d
                return s.recv(n)
        return read_frame(R())
    def drain(n=frames):
        for _ in range(n):
            try:
                fin,rsv,op,pl=nextframe(); P('  <-',describe(op,pl),'' if fin else '(frag)', f'rsv={rsv}' if rsv else '')
                if op==8: return True
            except (socket.timeout,TimeoutError): P('  <- (no frame)'); return False
            except EOFError: P('  <- EOF'); return True
            except ConnectionError as e: P('  <- ',type(e).__name__); return True
        return False
    closed=drain()
    for act in (after or []):
        if closed: break
        kind,*args=act
        if kind=='text': s.sendall(frame(1,args[0].encode())); P('  ->','TEXT',norm(args[0])[:60])
        elif kind=='bin': s.sendall(frame(2,args[0])); P('  ->','BIN',len(args[0]))
        elif kind=='ping': s.sendall(frame(9,args[0])); P('  -> PING')
        elif kind=='pong': s.sendall(frame(10,args[0])); P('  -> PONG')
        elif kind=='close': s.sendall(frame(8,struct.pack('!H',args[0])+args[1].encode())); P('  -> CLOSE',args[0])
        elif kind=='raw': s.sendall(args[0]); P('  -> RAW',args[1])
        elif kind=='sleep': time.sleep(args[0]); continue
        closed=drain(args[-1] if kind in('text','bin','ping','pong','close','raw') and isinstance(args[-1],int) and False else 2)
    try:
        s.settimeout(0.5)
        c=s.recv(10); P('  after: ', 'EOF' if not c else f'data {c[:6].hex()}')
    except (socket.timeout,TimeoutError): P('  after: still open')
    except ConnectionError as e: P('  after:',type(e).__name__)
    s.close()

ROUTES={
 'events':f'/api/v1/workspaces/{WS}/events',
 'live':f'/api/v1/workspaces/{WS}/live',
 'page':f'/api/v1/workspaces/{WS}/pages/{PAGE}/collab?v=1',
 'task':f'/api/v1/workspaces/{WS}/tasks/{TASK}/collab?v=1',
}
BAD={'Authorization':'Bearer nope'}
for r,path in ROUTES.items():
    P(f'===== {r}')
    probe(f'{r} no auth',path)
    probe(f'{r} bad bearer',path,headers=BAD)
    probe(f'{r} bearer',path,headers=AUTH,after=[('ping',b'hi'),('text','{}'),('text','not json'),('text','x'*3000),])
    probe(f'{r} cookie',path,headers={'Cookie':COOKIE},after=[('bin',b'\x00\x01\x02'),('close',1000,'bye')])
    probe(f'{r} cookie+bearer',path,headers=dict(AUTH,Cookie=COOKIE))
    probe(f'{r} bearer, no origin header',path,headers=AUTH,origin=False)
    probe(f'{r} bearer, foreign origin',path,headers=AUTH,origin='https://evil.example')
    probe(f'{r} bearer, protocols',path,headers=AUTH,protocols='orbit, v1')
    probe(f'{r} bearer, deflate',path,headers=AUTH,ext='permessage-deflate; client_max_window_bits')
    probe(f'{r} bearer, version 8',path,headers=AUTH,version='8')
    probe(f'{r} bearer, no version',path,headers=AUTH,version=None)
    probe(f'{r} bearer, no key',path,headers=AUTH,key=False)
    probe(f'{r} bearer, no upgrade',path,headers=AUTH,upgrade=False)
    probe(f'{r} bearer, POST',path,method='POST',headers=AUTH)
    probe(f'{r} bearer, HEAD',path,method='HEAD',headers=AUTH)
    probe(f'{r} bearer, unmasked client frame',path,headers=AUTH,after=[('raw',frame(1,b'{}',mask=False),'unmasked text')])
    probe(f'{r} bearer, rsv bit',path,headers=AUTH,after=[('raw',frame(1,b'{}',rsv=4),'rsv1')])
    probe(f'{r} bearer, unknown opcode',path,headers=AUTH,after=[('raw',frame(3,b'{}'),'opcode 3')])
    probe(f'{r} bearer, fragmented ctl',path,headers=AUTH,after=[('raw',frame(9,b'x',fin=False),'ping fin=0')])
    probe(f'{r} bearer, bad close code',path,headers=AUTH,after=[('close',1005,'')])
    probe(f'{r} bearer, 2 fragments',path,headers=AUTH,after=[('raw',frame(1,b'{"type":',fin=False)+frame(0,b'"activity","idle":true}'),'frag text')])
    probe(f'{r} bearer, 126 byte text',path,headers=AUTH,after=[('text','{"a":"'+'x'*120+'"}')])
    probe(f'{r} bearer, 1100 byte text',path,headers=AUTH,after=[('text','{"a":"'+'x'*1090+'"}')])
    probe(f'{r} bearer, 70000 byte bin',path,headers=AUTH,after=[('bin',b'\x00'*70000)])
    probe(f'{r} bearer, after=0',path+('&' if '?' in path else '?')+'after=0',headers=AUTH)
    probe(f'{r} bearer, after=abc',path+('&' if '?' in path else '?')+'after=abc',headers=AUTH)
    probe(f'{r} bearer, bad ws id',path.replace(WS,'nope'),headers=AUTH)
    probe(f'{r} bearer, other ws id',path.replace(WS,'01a23dc1-0000-7000-8000-0000000c0ffe'),headers=AUTH)
    probe(f'{r} bearer, trailing slash',path.replace('?v=1','/?v=1') if '?' in path else path+'/',headers=AUTH)
# collab specifics
for r,kind,did in (('page','page',PAGE),('task','task',TASK)):
    P(f'===== {r} collab tickets')
    base=ROUTES[r]
    t=ticket(kind,did)
    probe(f'{r} ticket',base+'&ticket='+(t or 'NONE'),headers={})
    probe(f'{r} ticket (second use)',base+'&ticket='+(t or 'NONE'),headers={})
    probe(f'{r} ticket+bearer',base+'&ticket='+(t or 'NONE'),headers=AUTH)
    probe(f'{r} ticket+cookie',base+'&ticket='+(t or 'NONE'),headers={'Cookie':COOKIE})
    probe(f'{r} ticket garbage',base+'&ticket=garbage',headers={})
    probe(f'{r} ticket empty',base+'&ticket=',headers={})
    probe(f'{r} ticket truncated',base+'&ticket='+(t or 'NONE')[:-3],headers={})
    other=ticket('task' if kind=='page' else 'page',did)
    probe(f'{r} ticket other kind',base+'&ticket='+(other or 'NONE'),headers={})
    probe(f'{r} ticket other doc id',base+'&ticket='+(ticket(kind,'01a23dc1-0000-7000-8000-0000000c0ffe') or 'NONE'),headers={})
    st,_,b=http('POST','/api/v1/auth/socket-ticket',{'kind':'bad','id':did},headers=dict(AUTH,Origin=ORIGIN)); P('ticket bad kind',st,norm(str(b))[:150])
    st,_,b=http('POST','/api/v1/auth/socket-ticket',{'kind':kind,'id':'nope'},headers=dict(AUTH,Origin=ORIGIN)); P('ticket bad id',st,norm(str(b))[:150])
    st,_,b=http('POST','/api/v1/auth/socket-ticket',{'kind':kind,'id':did},headers={}); P('ticket anon',st,norm(str(b))[:150])
    probe(f'{r} v missing',base.replace('?v=1','?x=1'),headers=AUTH)
    probe(f'{r} v=2',base.replace('v=1','v=2'),headers=AUTH)
    probe(f'{r} v=abc',base.replace('v=1','v=abc'),headers=AUTH)
    probe(f'{r} epoch stale',base+'&epoch=stale',headers=AUTH)
    probe(f'{r} epoch 0',base+'&epoch=0',headers=AUTH)
# events ticket, live ticket
P('===== ticket on events/live')
probe('events ticket',ROUTES['events']+'?ticket='+(ticket('page',PAGE) or 'NONE'),headers={})
probe('live ticket',ROUTES['live']+'?ticket='+(ticket('page',PAGE) or 'NONE'),headers={})
# logout session then connect
st,_,b=http('POST','/api/v1/auth/login',{'email':'member@example.com','password':'password'},headers={}); T2=b.get('session_token')
http('POST','/api/v1/auth/logout',headers={'Authorization':'Bearer '+str(T2),'Origin':ORIGIN})
for r,path in ROUTES.items(): probe(f'{r} revoked session',path,headers={'Authorization':'Bearer '+str(T2)})
# member without access to a private workspace: use member in main ws? skip
print('\n'.join(out))
