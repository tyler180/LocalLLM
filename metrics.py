import re,json,pathlib
P=pathlib.Path
challengers = [f"hermes-{m}-{e}" for m in ("glimmer","ornith") for e in ("low","medium","high","xhigh")]
for name,log,lo,hi,status in [(n,n+".server",1,999,n) for n in challengers]+[('hermes-256-6','hermes-256-6.server',1,999,'hermes-256-6'),('hermes-128high-6','hermes-128high-6.server',1,999,'hermes-128high-6'),('hermes-128high-8','hermes-128high-8.server',1,999,'hermes-128high-8'),('hermes-128-6','hermes-128-6.server',1,999,'hermes-128-6'),('hermes-128-8','hermes-128-8.server',1,999,'hermes-128-8'),('hermes-eight','eight-server.log',1,999,'eight'),('hermes-eight2','eight2-server.log',1,999,'eight2'),('hermes-splash','splash.log',4,10,'hs'),('opencode-splash','splash.log',11,999,'os'),('hermes-mlx','hermes.server',0,999,''),('opencode-mlx','opencode.server',0,999,''),('hermes-low','ready.log',1,999,'low'),('hermes-gguf','gguf.log',1,999,'gg')]:
 if not P(name+'.end').exists():continue
 wall=int(P(name+'.end').read_text())-int(P(name+'.start').read_text())
 inp=out=secs=peak=calls=0
 for line in P(log).read_text().splitlines():
  if status:
   m=re.search(r'Done · request (\d+) · input (\d+) .*?output (\d+) .*? ([\d.]+) tok/s',line.replace(',',''))
   if not m or not lo<=int(m[1])<=hi:continue
   i,o=int(m[2]),int(m[3])
   s=o/float(m[4])
  else:
   if not line.startswith('METER '):continue
   _,i,c,o,t,s,p=line.split()
   i,o,s=int(i),int(o),float(s)
   peak=max(peak,int(p))
  inp+=i;out+=o;secs+=s;calls+=1
 if status and P(status+'.status').exists():peak=json.loads(P(status+'.status').read_text())['memory_actual']['peak_bytes']
 print(name,wall,calls,inp,out,round(out/max(secs,.01),1),round(peak/2**30,2))
