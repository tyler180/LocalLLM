import os,sys,subprocess as sp,time,json,urllib.request as u,signal,traceback,re
from pathlib import Path as P
os.chdir(P(__file__).resolve().parent.parent)
c=P('matrix')
import shutil
models={'glimmer':'mlx-community--Muse-Glimmer-1.5-30B-MLX-4bit','qwen':'mlx-community--Qwen4-35B-A3B-6bit-text'}
def get(path,body=None,port=18217):
 with u.urlopen(u.Request(f'http://127.0.0.1:{port}/'+path,data=json.dumps(body).encode() if body else None,headers={'Content-Type':'application/json'}),timeout=90) as r:
  s=r.read().decode()
  return s if path=='metrics' else json.loads(s)
def start(cmd,file):
 return sp.Popen(cmd,stdout=open(file,'w'),stderr=sp.STDOUT,start_new_session=True)
def stop(p):
 if p.poll()==None:
  os.killpg(p.pid,signal.SIGTERM)
  try:p.wait(25)
  except sp.TimeoutExpired:os.killpg(p.pid,signal.SIGKILL);p.wait()
def log(*args):print(time.ctime(),*args,flush=True)
def trial(f,e,n):
 model=models[f]
 name=f'hermes-matrix{n}-{f}-{e}'
 if P(name+'.end').exists():return
 assert not P(name).exists()
 prof='mx'+str(n)+f+e
 cfg=P.home()/'.hermes/profiles'
 if not (cfg/prof).exists():sp.run(['hermes','profile','create',prof,'--no-alias','--no-credentials'],check=True,stdout=sp.DEVNULL)
 def config(s):return s.replace('mlx-community/Muse-Glimmer-1.5-30B-MLX-4bit',model).replace('18192','18217').replace('18206','18217').replace('reasoning_effort: low','reasoning_effort: '+e).replace('--reasoning low','--reasoning '+e).replace('trial1286',prof)
 (cfg/prof/'config.yaml').write_text(config((cfg/'splash/config.yaml').read_text()))
 script=c/(name+'.sh')
 script.write_text(config(P('trial1286.sh').read_text().replace('mlx-community/Qwen4-35B-A3B-6bit-text',model).split('else\n')[0])+'fi\n')
 log(name,'load')
 base=P.home()/'local-llm'/('omlx-'+name)
 base.mkdir(exist_ok=True)
 settings={'is_pinned':True,'max_context_window':131072,'chat_template_kwargs':{'reasoning_effort':e},'forced_ct_kwargs':['reasoning_effort']}
 (base/'model_settings.json').write_text(json.dumps({'version':4,'models':{model:settings}}))
 (c/(name+'.settings')).write_text(json.dumps(settings))
 p=start(['/Applications/oMLX.app/Contents/MacOS/omlx-cli','serve','--headless','--base-path',str(base),'--model-dir',str(P.home()/'.omlx/models'),'--port','18217','--host','127.0.0.1','--max-concurrent-requests','1'],name+'.server')
 try:
  for i in range(120):
   assert p.poll()==None,'server exited'
   try:
    available=get('v1/models')['data']
    if available:break
   except OSError:pass
   time.sleep(2)
  else:raise RuntimeError('startup')
  log(name,[d for d in available if d['id']==model])
  assert any(d['id']==model and d.get('max_model_len')==131072 for d in available)
  log(name,'ready',str(get('v1/models/status'))[:100])
  a=start(['bash',str(script),'hermes',name[7:]],name+'.log')
  try:
   with open(name+'.rss','w') as out:
    end=time.monotonic()+1200
    while a.poll()==None:
     out.write(sp.check_output(['ps','-p',str(p.pid),'-o','rss='],text=True));out.flush()
     if time.monotonic()>=end:
      P(name+'.timeout').touch();break
     try:a.wait(3)
     except sp.TimeoutExpired:pass
  finally:stop(a)
  if not P(name+'.end').exists():P(name+'.end').write_text(str(int(time.time())))
  log(name,'exit',a.returncode)

 finally:stop(p)
 if (base/'stats.json').exists():shutil.copyfile(base/'stats.json',name+'.stats')
 if (base/'cache').is_dir() and not (base/'cache').is_symlink():shutil.rmtree(base/'cache')
 sp.run(['bash','challengers/verify.sh',name],check=True)
 log(name,'checked')

pid=int(P('splash.pid').read_text())
assert 'server.server' in sp.check_output(['ps','-p',str(pid),'-o','command='],text=True)
assert not get('status',port=18192)['active_requests'] and 'Glimmer' in get('v1/models',port=18192)['data'][0]['id']
os.kill(pid,signal.SIGTERM)
try:
 time.sleep(7)
 order=[('glimmer','low'),('qwen','high'),('glimmer','high'),('qwen','low')]
 for n in range(1,6):
  for f,e in order[n-1:]+order[:n-1]:
   trial(f,e,n)
finally:
 p=start(['sh','serve.sh'],c/'restored.log')
 P('splash.pid').write_text(str(p.pid))
 log('restoring Glimmer',p.pid)
