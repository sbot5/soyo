#!/bin/zsh -f
# 防止仓库再次长歪。规矩见 CLAUDE.md。
set -eu
cd "${0:A:h}/.."
fail() { print -u2 "check: $1"; exit 1 }
lines() { git ls-files -co --exclude-standard -- "$@" | xargs cat 2>/dev/null | wc -l | tr -d ' ' }

for d in internal/*(/N); do
  [[ ${d:t} == (infra|mind|memory|capabilities) ]] || fail "$d 不在四个模块里"
done
typeset -U tested=(**/*_test.go(N:h))
for d in $tested; do
  t=($d/*_test.go); (( $#t == 1 )) || fail "$d 有不止一个测试文件"
done
test=$(lines '*_test.go'); code=$(( $(lines '*.go') - test ))
(( code <= 10000 )) || fail "Go 代码 $code 行，超过 10000，先删再加"
(( code < 600 || test * 3 <= code )) || fail "测试 $test 行，超过代码 $code 行的三分之一"

# 公开仓库：密钥样式，加上本机私有词表（账号、群号、真名，一行一个，不进仓库）
files=(${(f)"$(git ls-files -co --exclude-standard)"})
grep -nIE 'gh[opsu]_[A-Za-z0-9]{30}|sk-[A-Za-z0-9_-]{30}|AIza[A-Za-z0-9_-]{30}|ya29\.|-----BEGIN [A-Z ]*PRIVATE KEY|/Users/[a-z]' -- $files && fail "像是密钥或本机路径"
LC_ALL=C grep -nI $'[^\t -~]' -- ${(M)files:#*.md} && fail "文档要用英文"
words=${SOYO_PRIVATE_WORDS:-$HOME/.config/soyo/private-words}
[[ ! -s $words ]] || ! grep -nIFf $words -- $files || fail "命中私有词表"

if (( code + test )); then
  [[ -z "$(gofmt -l .)" ]] || fail "gofmt"
  go vet ./...
  go test -race ./...
fi
print "check: 代码 $code 行，测试 $test 行"
