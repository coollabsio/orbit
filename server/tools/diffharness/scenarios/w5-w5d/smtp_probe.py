#!/usr/bin/env python3
# smtp_probe.py PORT: SMTP sessions with replies; prints a transcript
import socket, sys, time, ssl, re
port=int(sys.argv[1]); to=float(sys.argv[2]) if len(sys.argv)>2 else 4
def norm(s): return re.sub(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}','<uuid>',s)
class C:
    def __init__(s):
        s.s=socket.create_connection(('127.0.0.1',port),timeout=to); s.f=s.s.makefile('rb')
    def reply(s):
        lines=[]
        while True:
            try: l=s.f.readline()
            except (socket.timeout,TimeoutError): lines.append('<timeout>'); return lines
            except (ssl.SSLError,ConnectionError) as e: lines.append(f'<{type(e).__name__}>'); return lines
            if not l: lines.append('<closed>'); return lines
            l=l.decode(errors='replace').rstrip('\r\n'); lines.append(l)
            if len(l)<4 or l[3]!='-': return lines
    def send(s,b): s.s.sendall(b)
def run(name,cmds,raw=False,tls=False,limit=None):
    print(f'== {name}')
    try: c=C()
    except Exception as e: print('connect fail',e); return
    print('<',' | '.join(c.reply()))
    for cmd in cmds:
        if isinstance(cmd,tuple):
            kind,val=cmd
            if kind=='data':   # body then "."
                c.send(val+b'\r\n.\r\n' if not val.endswith(b'\r\n') else val+b'.\r\n'); show='<body %d bytes>'%len(val)
            elif kind=='rawdata':
                c.send(val); show='<raw %d bytes>'%len(val)
            elif kind=='sleep': time.sleep(val); continue
            elif kind=='tls':
                ctx=ssl.create_default_context(); ctx.check_hostname=False; ctx.verify_mode=ssl.CERT_NONE
                try:
                    c.s=ctx.wrap_socket(c.s,server_hostname='mx.orbit.test'); c.f=c.s.makefile('rb'); print('> <tls handshake ok>',c.s.version())
                except Exception as e: print('> <tls handshake failed>',type(e).__name__); break
                continue
            elif kind=='pipeline':
                c.send(b''.join(x.encode()+b'\r\n' for x in val)); print('> <pipeline>',' ; '.join(val))
                for _ in val:
                    r=c.reply(); print('<',' | '.join(r))
                    if r[-1] in ('<timeout>','<closed>'): break
                continue
        else:
            c.send(cmd.encode()+b'\r\n'); show=cmd if len(cmd)<100 else cmd[:60]+f'...<{len(cmd)} chars>'
        print('>',norm(show))
        r=c.reply(); print('<',' | '.join(norm(x) for x in r))
        if r[-1] in ('<closed>',) or r[0][:3] in ('221','421'): 
            time.sleep(0.2)
            break
    try:
        c.s.settimeout(0.5); d=c.s.recv(10); print('after: ','EOF' if not d else f'data {d[:10]!r}')
    except (socket.timeout,TimeoutError): print('after: still open')
    except Exception as e: print('after:',type(e).__name__)
    try: c.s.close()
    except Exception: pass

MSG=lambda n,extra='': ("From: Alice Example <alice@example.com>\r\nTo: dev@orbit.test\r\nSubject: Probe %d\r\nDate: Thu, 03 Dec 2026 10:00:00 +0000\r\nMessage-ID: <probe-%d@example.com>\r\n%s\r\nHello probe.\r\n..leading dot\r\n"%(n,n,extra)).encode()
E='EHLO client.example.com'; M='MAIL FROM:<alice@example.com>'; R='RCPT TO:<dev@orbit.test>'
run('ehlo only',[E,'QUIT'])
run('helo',['HELO client.example.com','MAIL FROM:<a@example.com>','QUIT'])
run('ehlo no arg',['EHLO','HELO','EHLO a b c','EHLO [127.0.0.1]','EHLO [IPv6:::1]','EHLO bad_name!','EHLO '+'a'*300,'QUIT'])
run('order errors',[M,R,'DATA','RCPT TO:<dev@orbit.test>',E,R,'DATA',M,M,R,'MAIL FROM:<b@example.com>','RSET','DATA','QUIT'])
run('basic delivery',[E,M,R,'RCPT TO:<nobody@orbit.test>','RCPT TO:<x@not-local.example>','RCPT TO:<support@ORBIT.TEST>','DATA',('data',MSG(1)),'QUIT'])
run('two messages',[E,M,R,'DATA',('data',MSG(2)),'MAIL FROM:<carol@example.com>','RCPT TO:<member@orbit.test>','DATA',('data',MSG(3)),'QUIT'])
run('null sender, postmaster',['HELO c.example.com','MAIL FROM:<>','RCPT TO:<postmaster>','RCPT TO:<postmaster@orbit.test>','RCPT TO:<abuse@orbit.test>','DATA',('data',MSG(4)),'QUIT'])
run('mail from syntax',[E,'mail from:<a@example.com>','RSET','MAIL FROM: <a@example.com>','RSET','MAIL FROM:a@example.com','RSET','MAIL FROM:<a@example.com','RSET','MAIL FROM:<a b@example.com>','RSET','MAIL FROM:<>', 'RSET','MAIL FROM:<@r.example:a@example.com>','RSET','MAIL FROM:<"q"@example.com>','RSET','MAIL FROM:<a@example.com> SIZE=100','RSET','MAIL FROM:<a@example.com> SIZE=99999999999','RSET','MAIL FROM:<a@example.com> SIZE=abc','RSET','MAIL FROM:<a@example.com> BODY=8BITMIME','RSET','MAIL FROM:<a@example.com> BODY=BINARYMIME','RSET','MAIL FROM:<a@example.com> SMTPUTF8','RSET','MAIL FROM:<a@example.com> FOO=bar','RSET','MAIL FROM:<a@example.com> RET=HDRS ENVID=x','RSET','MAIL FROM','MAIL','MAIL TO:<a@example.com>','QUIT'])
run('rcpt syntax',[E,M,'RCPT TO:<dev@orbit.test>','rcpt to:<dev@orbit.test>','RCPT TO: <dev@orbit.test>','RCPT TO:dev@orbit.test','RCPT TO:<dev@orbit.test','RCPT TO:<>','RCPT TO:<@route.example:dev@orbit.test>','RCPT TO:<dev%x@orbit.test>','RCPT TO:<"quoted"@orbit.test>','RCPT TO:<dev+tag@orbit.test>','RCPT TO:<DEV@orbit.test>','RCPT TO:<dev@ORBIT.TEST.>','RCPT TO:<dev@[127.0.0.1]>','RCPT TO:<dev@orbit.test> NOTIFY=NEVER','RCPT TO:<dev@orbit.test> ORCPT=rfc822;x','RCPT TO:<dev@orbit.test> FOO=1','RCPT TO','RCPT','RCPT FROM:<dev@orbit.test>','QUIT'])
run('many recipients',[E,M]+[f'RCPT TO:<u{i}@orbit.test>' for i in range(105)]+['RCPT TO:<dev@orbit.test>','QUIT'])
run('misc verbs',[E,'NOOP','NOOP x','RSET','RSET x','VRFY dev@orbit.test','VRFY','EXPN list','HELP','HELP MAIL','FOO bar','','   ','AUTH PLAIN AAAA','AUTH LOGIN','TURN','SEND FROM:<a@b>','SOML FROM:<a@b>','SAML FROM:<a@b>','ETRN x','X-FOO','quit extra'])
run('quit variants',[E,'quit'])
run('lowercase commands',['ehlo client.example.com','mail from:<a@example.com>','rcpt to:<dev@orbit.test>','data',('data',MSG(5)),'noop','quit'])
run('starttls before ehlo',['STARTTLS','QUIT'])
run('starttls ok',[E,'STARTTLS',('tls',0),E,M,R,'DATA',('data',MSG(6)),'STARTTLS','QUIT'])
run('starttls with arg',[E,'STARTTLS now','QUIT'])
run('starttls then plaintext cmd',[E,'STARTTLS','NOOP','QUIT'])
run('starttls mid-transaction',[E,M,'STARTTLS','RSET','QUIT'])
run('starttls pipelined injection',[E,('rawdata',b'STARTTLS\r\nMAIL FROM:<inj@example.com>\r\n'),'QUIT'])
run('bad data',[E,M,R,'DATA',('data',b'no headers at all\r\n'),'QUIT'])
run('data lf only',[E,M,R,'DATA',('rawdata',b'From: a@example.com\nTo: dev@orbit.test\nSubject: lf\n\nbody\n.\n'),'NOOP','QUIT'])
run('data bare cr',[E,M,R,'DATA',('rawdata',b'From: a@example.com\rTo: dev@orbit.test\r\n\r\nbody\r\n.\r\n'),'QUIT'])
run('data dot variants',[E,M,R,'DATA',('rawdata',b'Subject: x\r\n\r\n.\r\n'),'NOOP','MAIL FROM:<a@example.com>',R,'DATA',('rawdata',b'Subject: y\r\n\r\n..\r\n...\r\n.x\r\n.\r\n'),'QUIT'])
run('data 8bit',[E,'MAIL FROM:<a@example.com> BODY=8BITMIME',R,'DATA',('data',MSG(7,'Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n')+'ünïcode ✓ body\r\n'.encode()),'QUIT'])
run('data nul',[E,M,R,'DATA',('data',MSG(8)+b'nul\x00byte\r\n'),'QUIT'])
run('data long line',[E,M,R,'DATA',('data',MSG(9)+b'x'*5000+b'\r\n'),'NOOP','QUIT'])
run('data very long line',[E,M,R,'DATA',('data',MSG(10)+b'y'*70000+b'\r\n'),'NOOP','QUIT'])
run('data size ok (500k)',[E,'MAIL FROM:<a@example.com> SIZE=500000',R,'DATA',('data',MSG(11)+(b'z'*70+b'\r\n')*7000),'QUIT'])
run('data over limit (1.2M)',[E,M,R,'DATA',('data',MSG(12)+(b'z'*70+b'\r\n')*17000),'NOOP','QUIT'])
run('size declared over limit',[E,'MAIL FROM:<a@example.com> SIZE=2000000',R,'QUIT'])
run('size declared at limit',[E,'MAIL FROM:<a@example.com> SIZE=1048576',R,'MAIL FROM:<a@example.com> SIZE=1048577','QUIT'])
run('cmd line 512',[E,'NOOP '+'a'*500,'NOOP '+'a'*507,'NOOP '+'a'*508,'NOOP '+'a'*2000,'NOOP','QUIT'])
run('cmd line 100k',[E,'NOOP '+'a'*100000,'NOOP','QUIT'])
run('pipelining',[E,('pipeline',[M,R,'RCPT TO:<zzz@orbit.test>','DATA']),('data',MSG(13)),'QUIT'])
run('commands after quit',['QUIT','NOOP'])
run('rset keeps ehlo',[E,M,R,'RSET','DATA',M,R,'DATA',('data',MSG(14)),'QUIT'])
run('second EHLO mid transaction',[E,M,R,E,'DATA','QUIT'])
run('utf8 command',[E,'MAIL FROM:<tëst@example.com>','RSET','MAIL FROM:<a@example.com> SMTPUTF8','RCPT TO:<dëv@orbit.test>','QUIT'])
run('binary garbage',[('rawdata',b'\x00\x01\x02\xff\xfe\r\n'),'NOOP','QUIT'])
run('immediate close',[])
run('tls handshake at connect (smtps)',[])
print('== done')
