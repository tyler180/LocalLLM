set -e
for f in glimmer ornith; do
 for e in low medium high xhigh; do
  p=bench$f$e
  if [ ! -e ~/.hermes/profiles/$p ]; then hermes profile create "$p" --no-alias --isolated-auth --no-credentials --no-skills > $p.profile; fi
  echo "$p"
 done
done
