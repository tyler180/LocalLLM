import statistics as st,json,re,pathlib,csv
P=pathlib.Path
def tm(t):
 m,s=divmod(round(t),60)
 return f'{m}:{s:02}'
rows=[]
for f in sorted(P('.').glob('hermes-series*.checked')):
 n=f.stem
 def read(ext):return P(n+'.'+ext).read_text()
 elapsed=int(read('end'))-int(read('start'))
 server=read('server')
 req=[(int(a),float(b)) for a,b in re.findall(r'Done · request \d+ · input \d+ .*?output (\d+) .*? ([\d.]+) tok/s',server.replace(',',''))]
 tokens=sum(x for x,y in req)
 rate=tokens/sum(x/y for x,y in req)
 mem=json.loads(read('status'))['memory_actual']['peak_bytes']/2**30
 v=read('verify')
 checks=('go vet','go test','terraform validate','go.mod','.tf','README')
 issues=[x for x in checks if x not in v]
 if not re.search('gofmt -l .\nexit=0',v):issues.append('format')
 if re.search('exit=[^0]',v):issues.append('check')
 if 'exit=0' not in read('repeat') or re.search('exit=[^0]',read('repeat')):issues.append('race')
 if P(n+'.rebuild').exists() and 'No errors' in read('rebuild'):issues.append('Pass after independent build')
 elif 'No errors' not in read('zipcheck'):issues.append('ZIP deferred to Terraform' if n=='hermes-series5-qwen-low' else 'ZIP absent or invalid')
 if not any('resource "' in tf.read_text() for tf in P(n).rglob('*.tf')):issues.append('no Terraform resources')
 if any(json.loads(line).get('exit_code') for line in read('log').splitlines() if line.startswith('{"type": "result"')):issues.append('agent error')
 print(n,elapsed,tm(elapsed),tokens,round(rate,1),round(mem,2),issues,sorted(set(re.findall('effort (\\w+)',server))))
 rows.append([n,elapsed,tokens,round(rate,1),round(mem,2),', '.join(issues) or 'Pass'])
with open('four.csv','w') as out:
 w=csv.writer(out);w.writerow(['project','seconds','output_tokens','decode_tok_s','peak_GiB','checks']);w.writerows(rows)
for group in ('glimmer-high','glimmer-low','qwen-high','qwen-low'):
 rr=[r for r in rows if group in r[0]]
 for i in range(1,5):
  x=[r[i] for r in rr]
  if len(x)>1:print(group,i,*(round(f(x),2) for f in (st.mean,st.median,min,max,st.stdev)),round(100*st.stdev(x)/st.mean(x),1))
