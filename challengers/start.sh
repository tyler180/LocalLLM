set -e
for i in {1..200}; do
 if grep -q '^ornith-ai/' fetch.log; then break; fi
 sleep 3
done
exec python3 -u run.py
