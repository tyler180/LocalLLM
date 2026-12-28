from transformers import AutoTokenizer
from pathlib import Path
import hashlib
for m in ['mlx-community--Muse-Glimmer-1.5-30B-MLX-4bit','ornith-ai--Ornith-1.5-122B-MLX-4bit']:
 path=next((Path.home()/'.cache/huggingface/hub'/('models--'+m)/'snapshots').iterdir())
 print(m,path.name)
 try:
  t=AutoTokenizer.from_pretrained(str(path),local_files_only=True,trust_remote_code=False)
  for e in ['low','medium','high','xhigh']:
   s=t.apply_chat_template([dict(role='system',content='You are a coding assistant.'),dict(role='user',content='Write a test.')],tokenize=False,add_generation_prompt=True,reasoning_effort=e,enable_thinking=True)
   print(e,len(s),hashlib.sha256(s.encode()).hexdigest()[:20])
 except Exception as err: print(str(err)[:180])
