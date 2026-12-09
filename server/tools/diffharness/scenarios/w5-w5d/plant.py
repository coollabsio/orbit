#!/usr/bin/env python3
# plant.py PORT: creates data on a Rust server that retention cleans once it is old: trashed tasks/projects/pages,
# a trashed workspace, extra sessions, an export, chat file upload, page versions, an attachment
import sys, json, urllib.request, urllib.error, uuid
P=int(sys.argv[1]); O=f'http://127.0.0.1:{P}'
def http(m,path,body=None,h=None,raw=None,ctype=None):
    hh=dict(h or {}); hh['Origin']=O
    data=raw
    if body is not None: data=json.dumps(body).encode(); hh['Content-Type']='application/json'
    if ctype: hh['Content-Type']=ctype
    r=urllib.request.Request(O+path,data=data,method=m,headers=hh)
    try:
        x=urllib.request.urlopen(r); b=x.read(); return x.status,(json.loads(b) if b and b[:1] in b'[{' else b)
    except urllib.error.HTTPError as e:
        b=e.read(); 
        try: b=json.loads(b)
        except Exception: pass
        return e.code,b
def login(email='test@example.com'):
    r=urllib.request.Request(O+'/api/v1/auth/login',data=json.dumps({'email':email,'password':'password'}).encode(),headers={'Content-Type':'application/json'})
    return {'Authorization':'Bearer '+json.load(urllib.request.urlopen(r))['session_token']}
A=login()
for i in range(3): login()  # extra sessions
login('member@example.com')
st,ws=http('GET','/api/v1/workspaces',h=A); WS=ws[0]['id']
def mk(m,p,b=None,**k):
    st,r=http(m,p,b,h=A,**k); print(m,p.split('/')[-1] if len(p)>60 else p,st,file=sys.stderr); return r
st,sts=http('GET',f'/api/v1/workspaces/{WS}/projects',h=A); PROJ=sts['items'][0]['id']
status=mk('GET',f'/api/v1/workspaces/{WS}/projects/{PROJ}/statuses')['items'][0]['id']
tasks=[mk('POST',f'/api/v1/workspaces/{WS}/tasks',{'project_id':PROJ,'status_id':status,'title':f'planted {i}'}) for i in range(4)]
for t in tasks[:2]: mk('DELETE',f'/api/v1/workspaces/{WS}/tasks/{t["id"]}?expected_version={t["version"]}')
# attachment on a live task, one on a trashed task
boundary='b'+uuid.uuid4().hex
def multipart(name,fname,content):
    return (f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"; filename="{fname}"\r\nContent-Type: text/plain\r\n\r\n'.encode()+content+f'\r\n--{boundary}--\r\n'.encode())
for t in (tasks[2],tasks[0]):
    print(mk('POST',f'/api/v1/workspaces/{WS}/tasks/{t["id"]}/attachments',raw=multipart('file','a.txt',b'hello attachment'),ctype=f'multipart/form-data; boundary={boundary}'),file=sys.stderr) if False else mk('POST',f'/api/v1/workspaces/{WS}/tasks/{t["id"]}/attachments',raw=multipart('file','a.txt',b'hello attachment'),ctype=f'multipart/form-data; boundary={boundary}')
# project to trash with a task
pr=mk('POST',f'/api/v1/workspaces/{WS}/projects',{'name':'planted project','key':'PLP','color':'#5e6ad2'})
pst=mk('GET',f'/api/v1/workspaces/{WS}/projects/{pr["id"]}/statuses')['items'][0]['id']
mk('POST',f'/api/v1/workspaces/{WS}/tasks',{'project_id':pr['id'],'status_id':pst,'title':'in trashed project'})
mk('DELETE',f'/api/v1/workspaces/{WS}/projects/{pr["id"]}?expected_version={pr["version"]}')
# pages
pages=[mk('POST',f'/api/v1/workspaces/{WS}/pages',{'title':f'page {i}','kind':'page'}) for i in range(3)]
mk('POST',f'/api/v1/workspaces/{WS}/pages',{'title':'child','kind':'page','parent_id':pages[0]['id']})
mk('DELETE',f'/api/v1/workspaces/{WS}/pages/{pages[0]["id"]}?expected_version={pages[0]["version"]}')
# chat: an orphan chat file
convs=mk('GET',f'/api/v1/workspaces/{WS}/chat/conversations')
c0=(convs['items'] if isinstance(convs,dict) else convs)[0]['id']
print('chat conv',c0,file=sys.stderr)
mk('POST',f'/api/v1/workspaces/{WS}/chat/files?conversation_id={c0}',raw=multipart('file','c.txt',b'orphan chat file'),ctype=f'multipart/form-data; boundary={boundary}')
# export
mk('POST',f'/api/v1/workspaces/{WS}/exports',{})
# second workspace, trashed
w2=mk('POST','/api/v1/workspaces',{'name':'Planted second'})
mk('DELETE',f'/api/v1/workspaces/{w2["id"]}?expected_version={w2["version"]}')
print('planted',file=sys.stderr)
