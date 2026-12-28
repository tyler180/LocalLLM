from pathlib import Path as P
import csv,json,re,statistics as st
def tm(t):
 m,s=divmod(int(t+.5),60)
 return f'{m}:{s:02}'
rows=[]
for f in sorted(P('.').glob('hermes-matrix*.checked')):
 n=f.stem
 def read(ext):return P(n+'.'+ext).read_text()
 elapsed=int(read('end'))-int(read('start'))
 a=json.loads(read('stats'))
 tokens=a['total_completion_tokens']
 rate=tokens/max(.001,a['total_generation_duration'])
 v=read('verify')
 issues=[]
 if P(n+'.timeout').exists():issues.append('timeout')
 elif not any('"type": "result"' in l and json.loads(l).get('exit_code')==0 for l in read('log').splitlines() if l.startswith('{')):issues.append('agent error')
 for x in ['go vet','go test','terraform validate','go.mod','.tf','README']:
  if x not in v:issues.append(x+' missing')
 if not re.search('gofmt -l .\nexit=0',v):issues.append('format')
 if re.search('exit=[^0]',v):issues.append('check')
 if 'exit=0' not in read('repeat') or re.search('exit=[^0]',read('repeat')):issues.append('race')
 if not (P(n+'.rebuild').exists() and 'ELF' in read('rebuild') and 'archive_file' in read('rebuild')) and 'No errors' not in read('zipcheck') and not (P(n+'.rebuild').exists() and 'No errors' in read('rebuild')):issues.append('ZIP missing')
 if not any('resource "' in tf.read_text() for tf in P(n).rglob('*.tf')):issues.append('no TF resources')
 src=''.join(x.read_text() for x in P(n).rglob('*.go') if not x.name.endswith('_test.go'))
 sdk=''.join(str(src.count('.'+k+'(')) for k in ['CreateTags','AddTagsToResource','TagResources'])
 print(n,tm(elapsed),tokens,round(rate,1),sdk,issues)
 rows.append([n,elapsed,tokens,round(rate,1),', '.join(issues) or 'Pass'])
with open('matrix.csv','w') as out:
 w=csv.writer(out);w.writerow(['project','seconds','output_tokens','decode_tok_s','checks']);w.writerows(rows)
