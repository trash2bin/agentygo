#!/usr/bin/env bash
# Гейт проекта: форматирование, go.mod, статический анализ, тесты, уязвимости.
# Один и тот же набор запускается локально и в CI.
#
#   ./scripts/check.sh            всё, кроме уязвимостей
#   ./scripts/check.sh fmt        gofmt + gofumpt
#   ./scripts/check.sh lint       go.mod + go vet + staticcheck + golangci-lint
#   ./scripts/check.sh api        публичная поверхность против последнего тега
#   ./scripts/check.sh test       go test -race
#   ./scripts/check.sh vuln       govulncheck (медленно: тянет базу уязвимостей)
#
# CHECK_SKIP=golangci-lint — пропустить шаг (в CI линтер идёт своим образом).
# CHECK_TEST_FLAGS — дополнительные флаги go test (например -coverprofile=cover.out).
# CHECK_ALLOW_NO_TAG=1 — пропустить шаг api, когда предыдущего тега нет (тарбол, мелкий клон).
#
# Версии тулов живут только здесь; GOLANGCI_IMAGE в .gitlab-ci.yml меняется вместе с GOLANGCI_LINT.
set -euo pipefail
cd "$(dirname "$0")/.."

GOFUMPT=mvdan.cc/gofumpt@v0.12.0
STATICCHECK=honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOLANGCI=github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
GOVULNCHECK=golang.org/x/vuln/cmd/govulncheck@v1.9.0
APIDIFF=golang.org/x/exp/cmd/apidiff@v0.0.0-20261206190424-7640f1e0f9bf

skip=${CHECK_SKIP:-}
unchecked=
wants() { case ",${skip}," in *",$1,"*) return 1 ;; *) return 0 ;; esac; }
step() { printf '\n== %s\n' "$1"; }

# tool печатает путь к инструменту, доставляя его в GOBIN при отсутствии.
tool() {
	local name=$1 module=$2
	if command -v "$name" >/dev/null 2>&1; then
		command -v "$name"
		return 0
	fi
	printf '== доставка %s (%s)\n' "$name" "$module" >&2
	go install "$module" >&2
	printf '%s' "$(go env GOPATH)/bin/$name"
}

# go_files печатает пути .go из индекса и рабочих файлов, включая ещё не добавленные
# в git, но исключая игнорируемое и удалённое: иначе CI проверяет не то, что в правке.
go_files() {
	if git rev-parse --git-dir >/dev/null 2>&1; then
		git ls-files -z --cached --others --exclude-standard -- '*.go' |
			while IFS= read -r -d '' path; do
				[ -e "$path" ] && printf '%s\0' "$path"
			done
	else
		find . -name '*.go' -not -path './.cache/*' -not -path './.git/*' -not -path './vendor-refs/*' -print0
	fi
}

fmt_by() {
	local unformatted
	unformatted=$(go_files | xargs -0 "$1" -l)
	if [ -n "$unformatted" ]; then
		printf '%s\n' "$unformatted"
		return 1
	fi
}

fmt_step() {
	step gofmt
	fmt_by "$(command -v gofmt)"

	step gofumpt
	fmt_by "$(tool gofumpt "$GOFUMPT")"
}

# size_step держит правило «файл не длиннее 1000 строк»: без него единичный файл
# разрастался незаметно для гейта.
size_step() {
	local long
	long=$(go_files | xargs -0 wc -l | awk '$2 != "total" && $1 > 1000 {print $2 ": " $1 " строк"}')
	if [ -n "$long" ]; then
		printf '%s
' "$long"
		return 1
	fi
}

lint_step() {
	step mod
	go mod tidy -diff
	go mod verify

	step 'размер файлов'
	size_step

	step vet
	go vet ./...

	step staticcheck
	"$(tool staticcheck "$STATICCHECK")" ./...

	wants golangci-lint || return 0
	step golangci-lint
	"$(tool golangci-lint "$GOLANGCI")" run
}

# core_version печатает major.minor без предрелиза: v0.1.1-rc.1 -> v0.1.
core_version() {
	local version=${1%%-*}
	printf '%s' "${version%.*}"
}

# version_is_release: $1 новее $2 или выпускает его предрелиз. Сравнение числовое:
# sort -V ведёт себя по-разному в разных системах и путает предрелиз с релизом.
version_is_release() {
	local pending=${1#v} last=${2#v}
	local pending_core=${pending%%-*} last_core=${last%%-*}
	local pending_pre="" last_pre=""
	[ "$pending_core" != "$pending" ] && pending_pre=${pending#*-}
	[ "$last_core" != "$last" ] && last_pre=${last#*-}
	local a b i
	IFS=. read -r -a a <<<"$pending_core"
	IFS=. read -r -a b <<<"$last_core"
	for i in 0 1 2; do
		[ "${a[i]:-0}" -gt "${b[i]:-0}" ] && return 0
		[ "${a[i]:-0}" -lt "${b[i]:-0}" ] && return 1
	done
	# номера равны: предрелиз выпускается, а второй предрелиз той же версии — нет
	[ -z "$pending_pre" ] && [ -n "$last_pre" ]
}

# api_unchecked решает, что делать без базы для сравнения: пропуск только по явной
# ручке, иначе провал. Проверка, которая выключается сама, хуже отсутствующей.
api_unchecked() {
	if [ -n "${CHECK_ALLOW_NO_TAG:-}" ]; then
		unchecked=' (api не проверялся)'
		printf '%s: шаг пропущен по CHECK_ALLOW_NO_TAG\n' "$1"
		return 0
	fi
	printf '\n%s.\n%s\nПропустить шаг явно: CHECK_ALLOW_NO_TAG=1 %s api\n' "$1" "$2" "$0" >&2
	return 1
}

# api_step сверяет экспортируемую поверхность с последним тегом: ломающее изменение
# допустимо только объявленным: минорным VERSION или маркером BREAKING с версией релиза.
api_step() {
	step api
	if [ ! -f VERSION ]; then
		printf 'нет файла VERSION\n' >&2
		return 1
	fi
	local last pending module tmp tree diff apidiff
	last=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null || true)
	if [ -z "$last" ]; then
		api_unchecked 'тегов нет: сравнивать поверхность не с чем' 'Доставь теги: git fetch --tags' || return 1
		return 0
	fi
	if ! git cat-file -e "$last^{commit}" 2>/dev/null; then
		api_unchecked "коммита $last нет в клоне: мелкий клон" 'Доставь историю с тегами: git fetch --tags --unshallow' || return 1
		return 0
	fi
	pending=$(tr -d '[:space:]' <VERSION)
	module=$(go list -m)
	tmp=$(mktemp -d)
	tree=$tmp/tree
	apidiff=$(tool apidiff "$APIDIFF")
	git worktree add --detach --quiet "$tree" "$last"
	(cd "$tree" && "$apidiff" -m -w "$tmp/base.api" "$module")
	git worktree remove "$tree" 2>/dev/null || rm -rf "$tree"
	git worktree prune
	diff=$("$apidiff" -m -incompatible "$tmp/base.api" "$module") || {
		# apidiff различает исходы кодом: несовместимости он отдаёт с нулём, а код 1
		# значит, что сравнить не удалось, — это сбой гейта, а не совместимость
		rm -rf "$tmp"
		printf 'apidiff не смог сравнить поверхность с %s\n' "$last" >&2
		return 1
	}
	rm -rf "$tmp"
	if [ -z "$diff" ]; then
		printf 'совместимо с %s\n' "$last"
		return 0
	fi
	printf '%s\n' "$diff"
	if [ "$pending" = "$last" ]; then
		printf '\nVERSION не поднят после релиза %s: ломающее изменение объявлять нечем\n' "$last" >&2
		return 1
	fi
	if ! version_is_release "$pending" "$last"; then
		printf '\nVERSION %s не новее последнего тега %s\n' "$pending" "$last" >&2
		return 1
	fi
	if [ "$(core_version "$pending")" = "$(core_version "$last")" ]; then
		local declared=""
		if [ -f BREAKING ]; then
			declared=$(head -n1 BREAKING | tr -d '[:space:]')
		fi
		if [ "$declared" != "$pending" ]; then
			printf '\n%s ломает публичную поверхность, а %s — патч: подними VERSION до минора или объяви ломающее маркером BREAKING\n' "$pending" "$last" >&2
			return 1
		fi
		# локальный прогон видит файл на диске, CI — только закоммиченный
		if ! git ls-files --error-unmatch BREAKING >/dev/null 2>&1; then
			printf '\nмаркер BREAKING не в индексе git: CI его не увидит\n' >&2
			return 1
		fi
		printf '\nломающее изменение объявлено маркером BREAKING: %s\n' "$pending"
		return 0
	fi
	if [ -f BREAKING ]; then
		printf '\nмаркер BREAKING называет %s, а релиз объявлен как %s: удали маркер\n' \
			"$(head -n1 BREAKING | tr -d '[:space:]')" "$pending" >&2
	fi
	printf '\nломающее изменение объявлено: %s -> %s\n' "$last" "$pending"
}

test_step() {
	step test
	# shellcheck disable=SC2086 # CHECK_TEST_FLAGS задаётся набором флагов через пробел
	go test -race -count=1 ${CHECK_TEST_FLAGS:-} ./...
}

vuln_step() {
	step govulncheck
	"$(tool govulncheck "$GOVULNCHECK")" ./...
}

case "${1:-all}" in
all)
	fmt_step
	lint_step
	api_step
	test_step
	;;
fmt) fmt_step ;;
lint) lint_step ;;
api) api_step ;;
test) test_step ;;
vuln) vuln_step ;;
*)
	printf 'usage: %s [all|fmt|lint|api|test|vuln]\n' "$0" >&2
	exit 2
	;;
esac

printf '\nOK%s\n' "$unchecked"
