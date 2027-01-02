#!/bin/zsh -f
# A version is a directory containing soyo and release.json. The initial build lives in bin itself.
SOYO_HOME=${SOYO_HOME:-$HOME/soyo}
export SOYO_HOME=${SOYO_HOME:a}
cd "$SOYO_HOME/bin" || exit 1
export SOYO_RUN=1 PATH="$PATH:$HOME/.local/bin:/opt/homebrew/bin"
[[ -L current ]] || ln -s . current || exit 1
exec 3<&0
trap 'kill $pid 2>/dev/null; exit' INT TERM
while true; do
  new=
  if [[ -L next ]]; then
    [[ -x next/soyo && -s next/release.json ]] || exit 1
    ln -sfn "$(readlink current)" last && mv -fh next current || exit 1
    new=1
  fi
  active=$(readlink current) || exit 1
  rm -f ready
  ./current/soyo "$@" <&3 3<&- 2> >(tee run.log | tee -a ../soyo.log >&2) &
  pid=$! began=$SECONDS
  if [[ -n $new ]]; then
    while [[ ! -e ready ]] && kill -0 $pid 2>/dev/null; do
      (( SECONDS - began < 90 )) || kill $pid
      sleep 0.5
    done
  fi
  wait $pid; code=$?
  [[ $(readlink current) == "$active" ]] || continue # /back
  if [[ -n $new && ! -L next ]] && (( SECONDS - began < 600 )); then
    sleep 0.5 # let tee finish run.log
    mv -fh last current || exit 1
    { print "跑了 $((SECONDS - began)) 秒就停了"; grep -m1 -A3 '^panic' run.log || tail -n 3 run.log; } > why
    continue
  fi
  (( code )) && sleep 5
  (( code )) || [[ -L next ]] || exit 0
done
