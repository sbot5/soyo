#!/bin/zsh -l
# Keeps soyo running and swaps versions. Copy it to ~/soyo/bin and start her with it.
# bin/next is a new build waiting to go live. bin/last is the build it replaced.
# A new build has to be ready within 90 seconds and stay up for 10 minutes, or the old one comes back.
cd ${SOYO_HOME:-$HOME/soyo}/bin || exit 1
export SOYO_RUN=1
exec 3<&0 # when stdin is a terminal, zsh hands a background job /dev/null instead
trap 'kill $pid 2>/dev/null; exit' INT TERM
while true; do
  new=
  if [[ -e next ]]; then mv -f soyo last && mv next soyo && new=1; fi
  rm -f ready
  ./soyo "$@" <&3 3<&- 2> >(tee run.log | tee -a ../soyo.log >&2) &
  pid=$! began=$SECONDS
  if [[ -n $new ]]; then
    while [[ ! -e ready ]] && kill -0 $pid 2>/dev/null; do
      (( SECONDS - began < 90 )) || kill $pid
      sleep 0.5
    done
  fi
  wait $pid; code=$?
  if [[ -n $new ]] && (( code && SECONDS - began < 600 )); then
    sleep 0.5 # let tee finish run.log
    { print "跑了 $((SECONDS - began)) 秒就停了"; grep -m1 -A3 '^panic' run.log || tail -n 3 run.log } > why
    mv -f soyo broken && mv last soyo
    continue
  fi
  (( code )) && sleep 5
  (( code )) || [[ -e next ]] || exit 0
done
