#!/bin/zsh -f
# 防止仓库再次长歪。规矩见 CLAUDE.md。
set -eu
cd "${0:A:h}/.."
fail() { print -u2 "check: $1"; exit 1 }
# 按工作树计数，包含新文件，跳过已迁走但索引中仍有的旧路径。
files=()
for file in ${(f)"$(git ls-files -co --exclude-standard)"}; do
  [[ -f $file ]] && files+=("$file")
done
lines() { cat /dev/null ${(M)files:#$~1} | wc -l | tr -d ' ' }

for d in internal/*(/N); do
  [[ ${d:t} == (infra|mind|memory|capabilities) ]] || fail "$d 不在四个模块里"
done
typeset -A tested
for file in ${(M)files:#*_test.go}; do
  d=${file:h}
  [[ -z ${tested[$d]-} ]] || fail "$d 有不止一个测试文件"
  tested[$d]=1
done
test=$(lines '*_test.go'); code=$(( $(lines '*.go') - test ))
# 本地对比 HEAD，CI 传入推送前或 PR 目标提交。只提醒有净增长的部分。
base=${1:-HEAD}
previous() { git grep -h '^' "$base" -- "$@" | wc -l }
warn() { print -u2 "${GITHUB_ACTIONS:+::warning::}check: $1" }
if (( code > 10000 )); then
  added=$(( code - $(previous '*.go' ':!*_test.go') ))
  (( added <= 0 )) || warn "Go 代码 $code 行（+$added），超过 10000 行，请说明增长原因和复用情况"
fi
if (( code >= 600 && test * 3 > code )); then
  added=$(( test - $(previous '*_test.go') ))
  (( added <= 0 )) || warn "测试 $test 行（+$added），超过生产代码的三分之一，请检查重复场景"
fi

# 公开仓库：密钥样式，加上本机私有词表（账号、群号、真名，一行一个，不进仓库）
grep -nIE 'gh[opsu]_[A-Za-z0-9]{30}|sk-[A-Za-z0-9_-]{30}|AIza[A-Za-z0-9_-]{30}|ya29\.|-----BEGIN [A-Z ]*PRIVATE KEY|/Users/[a-z]' -- $files && fail "像是密钥或本机路径"
LC_ALL=C grep -nI $'[^\t -~]' -- ${(M)files:#*.md} && fail "文档要用英文"
words=${SOYO_PRIVATE_WORDS:-$HOME/.config/soyo/private-words}
[[ ! -s $words ]] || ! grep -nIFf $words -- $files || fail "命中私有词表"

# 工具验收仅检出 tools 和本脚本。工具目录里的代码只能在沙箱中执行。
goFiles=(${(M)files:#*.go})
if (( $#goFiles )); then
  formatted=$(gofmt -l $goFiles) || fail "gofmt"
  [[ -z $formatted ]] || fail "gofmt: $formatted"
fi
if [[ -d cmd || -d internal ]]; then
  imports=$(go list -f '{{range .Imports}}{{$.Name}} {{.}}{{"\n"}}{{end}}' ./internal/{infra,memory,capabilities})
  for dep in ${(f)imports}; do
    [[ $dep != *" github.com/sbot5/soyo/internal/"* || $dep == "capabilities github.com/sbot5/soyo/internal/infra" ]] || fail "跨模块依赖：$dep"
  done
  grep -hoE 'infra\.[[:alnum:]_]+' internal/capabilities/*.go |
    grep -vE '^infra\.(Agents|ACP|Block|Profile|FullAccess|ReadOnly|WorkspaceWrite|SwitchAGY)$' && fail "行动执行只能使用模型能力"
  go vet ./cmd/... ./internal/...
  # 场景通过外部进程读取工具和启动脚本，Go 测试缓存看不到这些文件的变动。
  go test -count=1 -race ./cmd/... ./internal/...
fi
print "check: 代码 $code 行，测试 $test 行"
