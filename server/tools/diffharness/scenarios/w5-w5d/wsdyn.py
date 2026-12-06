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


import threading
def epoch(kind,i):
    st,_,b=http('GET',f'/api/v1/workspaces/{WS}/{kind}/{i}',headers=AUTH); return b.get('collab_epoch') if isinstance(b,dict) else None
EP=epoch('pages',PAGE); ET=epoch('tasks',TASK); print('epochs',EP,ET,file=sys.stderr)
ROUTES={
 'events':f'/api/v1/workspaces/{WS}/events',
 'live':f'/api/v1/workspaces/{WS}/live',
 'page':f'/api/v1/workspaces/{WS}/pages/{PAGE}/collab?v=1&epoch={EP}',
 'task':f'/api/v1/workspaces/{WS}/tasks/{TASK}/collab?v=1&epoch={ET}',
}
def dyn(name,path,action,wait=22,hdrs=None):
    # open, then run action(), then read frames until close or timeout; print the close code and its delay bucket
    s=socket.create_connection((HOST,PORT),timeout=wait)
    k=base64.b64encode(os.urandom(16)).decode()
    h=[f'GET {path} HTTP/1.1',f'Host: {HOST}:{PORT}','Connection: Upgrade','Upgrade: websocket','Sec-WebSocket-Version: 13',f'Sec-WebSocket-Key: {k}',f'Origin: {ORIGIN}']+[f'{a}: {b}' for a,b in hdrs.items()]
    s.sendall(('\r\n'.join(h)+'\r\n\r\n').encode())
    buf=b''
    while b'\r\n\r\n' not in buf: buf+=s.recv(4096)
    head,_,rest=buf.partition(b'\r\n\r\n'); status=head.split(b'\r\n')[0].decode()
    if '101' not in status: P(f'--- {name}: {status}'); return
    pend=[rest]
    class R:
        def recv(self,n):
            if pend[0]: d,pend[0]=pend[0][:n],pend[0][n:]; return d
            return s.recv(n)
    s.settimeout(1.5)
    frames=[]
    def drain(limit):
        t0=time.time()
        while time.time()-t0<limit:
            try: fin,rsv,op,pl=read_frame(R()); frames.append(describe(op,pl)); 
            except (socket.timeout,TimeoutError): continue
            except Exception as e: frames.append('EOF/'+type(e).__name__); return True
            if op==8: return True
        return False
    drain(2)
    t=time.time(); action(); closed=drain(wait); dt=time.time()-t
    # collapse event frames
    P(f'--- {name}'); 
    for f in frames: P('  <-',f)
    P('  closed' if closed else '  still open', 'within' ,'<5s' if dt<5 else '<10s' if dt<10 else '<16s' if dt<16 else '<22s')
    s.close()
def other_login():
    st,_,b=http('POST','/api/v1/auth/login',{'email':'member@example.com','password':'password'},headers={}); return b['session_token']
# logout while connected
for r in ROUTES:
    T=other_login()
    # member must be a member of the workspace (seed: yes) and see the page (public)
    dyn(f'{r}: logout while connected',ROUTES[r],lambda: http('POST','/api/v1/auth/logout',headers={'Authorization':'Bearer '+T,'Origin':ORIGIN}),hdrs={'Authorization':'Bearer '+T})
# page trashed / locked while connected
dyn('page: trashed while connected',ROUTES['page'],lambda: http('DELETE',f'/api/v1/workspaces/{WS}/pages/{PAGE}?expected_version=0',headers=dict(AUTH,Origin=ORIGIN)),hdrs=AUTH)
st,_,pg2=http('POST',f'/api/v1/workspaces/{WS}/pages',{'title':'lock probe','kind':'page'},headers=dict(AUTH,Origin=ORIGIN)); P2=pg2['id']
dyn('page: locked while connected',f'/api/v1/workspaces/{WS}/pages/{P2}/collab?v=1&epoch='+str(epoch('pages',P2)),lambda: http('POST',f'/api/v1/workspaces/{WS}/pages/{P2}/lock',{'locked':True},headers=dict(AUTH,Origin=ORIGIN)),hdrs=AUTH)
dyn('task: trashed while connected',ROUTES['task'],lambda: http('DELETE',f'/api/v1/workspaces/{WS}/tasks/{TASK}?expected_version=0',headers=dict(AUTH,Origin=ORIGIN)),hdrs=AUTH)
# idle: no frames sent for 25 s
dyn('events: idle 25s',ROUTES['events'],lambda: time.sleep(23),wait=4,hdrs=AUTH)
dyn('live: idle 25s',ROUTES['live'],lambda: time.sleep(23),wait=4,hdrs=AUTH)
print('\n'.join(out))
