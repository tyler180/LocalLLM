import json,time,subprocess,os,signal,urllib.request,traceback,sys
from pathlib import Path as P
base=P.cwd().parent
os.chdir(base)
c=P('challengers')
models={'glimmer':'mlx-community/Muse-Glimmer-1.5-30B-MLX-4bit','qwen':'mlx-community/Qwen4-35B-A3B-6bit-text'}
port=18217
def get(key,port=port):
 return json.load(urllib.request.urlopen(f'http://127.0.0.1:{port}/{key}',timeout=10))
def start(args,log):
 return subprocess.Popen(args,stdout=open(log,'w'),stderr=subprocess.STDOUT,start_new_session=True)
def stop(p):
 if p.poll() is None:
  os.killpg(p.pid,signal.SIGTERM)
  try:p.wait(20)
  except subprocess.TimeoutExpired:os.killpg(p.pid,signal.SIGKILL);p.wait()
def waitfor(check,timeout=1800):
 for i in range(timeout//3):
  if check():return
  time.sleep(3)
 raise TimeoutError()
def trial(f,e,n):
 m=models[f]
 prof='cross'+f+str(n)
 name=f'hermes-series{n}-{f}-{e}'
 if P(name+'.end').exists():return
 assert not P(name).exists(),name
 if not (P.home()/'.hermes/profiles'/prof).exists():subprocess.run(['hermes','profile','create',prof,'--no-alias','--no-credentials'],check=True,stdout=subprocess.DEVNULL)
 cfg=P.home()/'.hermes/profiles'
 (cfg/prof/'config.yaml').write_text((cfg/'splash/config.yaml').read_text().replace('mlx-community/Qwen4-35B-A3B-6bit-text',m).replace('18192',str(port)).replace('reasoning_effort: low','reasoning_effort: '+e))
 script=P('trial1286.sh').read_text().split('else\n')[0].replace('trial1286',prof).replace('18206',str(port)).replace('mlx-community/Qwen4-35B-A3B-6bit-text',m).replace('--reasoning low','--reasoning '+e)+'fi\n'
 (c/(name+'.sh')).write_text(script)
 print(time.ctime(),name,'load')
 p=start(['/opt/homebrew/bin/splash','serve','--model',m,'--language-only','--host','127.0.0.1','--port',str(port),'--max-context','131072'],name+'.server')
 try:
  for i in range(150):
   if p.poll()!=None:raise RuntimeError('server failed '+name)
   try:d=get('v1/models')['data'][0];break
   except OSError:time.sleep(2)
  print(time.ctime(),d['id'],d.get('reasoning'),d['context_length'])
  assert d['context_length']==131072 and d['id']==m
  a=start(['bash',str(c/(name+'.sh')),'hermes',name[7:]],name+'.log')
  try:a.wait(1200)
  except subprocess.TimeoutExpired:
   print(name,'timeout')
   P(name+'.timeout').touch()
   stop(a)
   if not P(name+'.end').exists():P(name+'.end').write_text(str(int(time.time())))
  print(time.ctime(),name,a.returncode)
  P(name+'.status').write_text(json.dumps(get('status')))
  for i in range(30):
   if not get('status')['active_requests']:break
   time.sleep(1)
 finally:stop(p)
 time.sleep(4)
def main():
 target=sys.argv[1:]
 pid=int(P('splash.pid').read_text())
 assert 'server.server' in subprocess.check_output(['ps','-p',str(pid),'-o','command='],text=True)
 assert not get('status',18192)['active_requests'] and 'Qwen4-35B-A3B-6bit-text' in get('v1/models',18192)['data'][0]['id']
 os.kill(pid,signal.SIGTERM)
 try:
  time.sleep(6)
  for n in range(1,6):
   for f,e in [('qwen','high'),('glimmer','low')]:
    trial(f,e,n)
    subprocess.run(['bash','challengers/verify.sh',f'hermes-series{n}-{f}-{e}'],check=True)
 finally:
  p=start(['sh','serve.sh'],c/'cross-restored.log')
  P('splash.pid').write_text(str(p.pid))
  print(time.ctime(),'restoring Qwen',p.pid)
main()
