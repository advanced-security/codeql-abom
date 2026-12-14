#!/usr/bin/env bash
#
# Asserts that every version naming the same thing says the same thing.
#
# Exact pins appear in suites, manifests and lock files; all three must agree.
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

fail=0
note() {
	echo "check-versions: $1"
	fail=1
}

cli=$(tr -d '[:space:]' <.codeql-version)
cli=${cli#v}

# The pin names a CodeQL CLI release, and those never carry a pre-release suffix.
if ! [[ "$cli" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	note ".codeql-version is v$cli, which is not a CodeQL CLI release"
fi

# Packs track the CLI version; a pre-release of that same version, such as `2.27.1-next.1`, is a
# further ABOM release against the same CLI. Every pack is part of one release.
abom=""
for manifest in ql/*/lib/codeql-pack.yml ql/*/*/src/codeql-pack.yml ql/*/*/test/codeql-pack.yml; do
	[ -e "$manifest" ] || continue
	version=$(awk '/^version:/ {print $2; exit}' "$manifest")
	case "$version" in
	"$cli" | "$cli"-*) ;;
	*) note "$manifest is $version, but .codeql-version is $cli" ;;
	esac
	if [ -z "$abom" ]; then
		abom=$version
		first=$manifest
	elif [ "$version" != "$abom" ]; then
		note "$manifest is $version, but $first is $abom"
	fi

	# An exact upstream pin is what the lock file resolved, never a version upstream did not publish.
	lock="$(dirname "$manifest")/codeql-pack.lock.yml"
	while read -r dep pin; do
		locked=$(awk -v p="$dep:" '$1 == p {getline; print $2; exit}' "$lock" 2>/dev/null)
		if [ "$locked" != "$pin" ]; then
			note "$manifest pins $dep $pin, but $lock resolved ${locked:-nothing}"
		fi
	done < <(awk '/^dependencies:/ {deps=1; next}
	              /^[^[:space:]]/ {deps=0}
	              deps && $1 ~ /:$/ && $2 ~ /^[0-9]/ {print substr($1, 1, length($1)-1), $2}' "$manifest")
done

# Suite pins must match the owning pack and its lock file.
while IFS= read -r suite; do
	pack_dir=$suite
	while [ "$pack_dir" != "." ] && [ ! -f "$pack_dir/codeql-pack.yml" ]; do
		pack_dir=$(dirname "$pack_dir")
	done
	if [ ! -f "$pack_dir/codeql-pack.yml" ]; then
		note "$suite is not inside a pack"
		continue
	fi

	# Process substitution keeps `fail` in this shell.
	while read -r from version; do
		declared=$(awk -v p="$from:" '$1 == p {print $2; exit}' "$pack_dir/codeql-pack.yml")
		if [ -z "$declared" ]; then
			note "$suite selects from $from, which $pack_dir/codeql-pack.yml does not depend on"
		elif [ "$declared" != "$version" ]; then
			note "$suite pins $from $version, but $pack_dir/codeql-pack.yml declares $declared"
		fi
		locked=$(awk -v p="$from:" '$1 == p {getline; print $2; exit}' \
			"$pack_dir/codeql-pack.lock.yml" 2>/dev/null)
		if [ -n "$locked" ] && [ "$locked" != "$version" ]; then
			note "$suite pins $from $version, but the lock file resolved $locked"
		fi
	done < <(awk '/^[[:space:]]*from:/ {from=$2; next}
	              /^[[:space:]]*version:/ && from != "" {print from, $2; from=""}' "$suite")
done < <(find ql -name '*.qls')

# ql-mcp releases alongside the CodeQL CLI, and ABOM names that release, never a pre-release of
# it. Read whole, so a suffix is compared rather than cut off.
tools=$(sed -n 's/.*toolsPackName + "@\([^"]*\)".*/\1/p' internal/runner/printast.go | sed -n 1p)
if [ "$tools" != "$cli" ]; then
	note "internal/runner/printast.go pins ql-mcp's tool pack at ${tools:-nothing}, but .codeql-version is $cli"
fi
qlmcp=$(sed -n 's/.*codeql-development-mcp-server@\([^" ]*\).*/\1/p' internal/harness/copilot.go | sed -n 1p)
if [ "$qlmcp" != "$cli" ]; then
	note "internal/harness/copilot.go starts ql-mcp ${qlmcp:-nothing}, but .codeql-version is $cli"
fi

# The operator's pack is scaffolded against ABOM's actions library.
lib=$(awk '$1 == "codeql/actions-all:" {print $2; exit}' ql/actions/lib/codeql-pack.yml)
scaffold=$(sed -n 's/.*ActionsAll = "\([^"]*\)".*/\1/p' internal/customql/customql.go | sed -n 1p)
if [ "$scaffold" != "$lib" ]; then
	note "internal/customql/customql.go scaffolds codeql/actions-all ${scaffold:-nothing}, but ql/actions/lib pins $lib"
fi

# The image builds with the Go the module names, pinned by digest like every base it starts from.
# The module names it by its toolchain line, or without one by its go line.
toolchain=$(awk '$1 == "toolchain" {sub(/^go/, "", $2); t = $2} $1 == "go" {g = $2} END {print (t != "" ? t : g)}' go.mod 2>/dev/null || true)
image_go=$(sed -n 's/^FROM .*golang:\([0-9.]*\)-.*/\1/p' infra/docker/Dockerfile 2>/dev/null | sed -n 1p)
if [ -z "$toolchain" ]; then
	note "go.mod names no Go to build the image with"
elif [ "$image_go" != "$toolchain" ]; then
	note "infra/docker/Dockerfile builds with Go ${image_go:-unpinned}, but go.mod names go$toolchain"
fi
# A pod's home is read-only, so the tool pack PrintAST runs is downloaded into the image rather than on
# first use: the pack printast.go names, at the CLI's version, as its pin above is.
tools_pack=$(sed -n 's/^const toolsPackName = "\([^"]*\)".*/\1/p' internal/runner/printast.go)
if ! grep -F 'pack download' infra/docker/Dockerfile 2>/dev/null | grep -F "${tools_pack:-?}@" | grep -qF .codeql-version; then
	note "infra/docker/Dockerfile does not download ${tools_pack:-the tool pack} at .codeql-version's release, which PrintAST runs"
fi
# The image installs the CodeQL CLI and Node only at bytes pinned here, for each architecture it builds:
# a checksum fetched beside an archive cannot tell a replaced archive from the real one.
node=$(tr -d '[:space:]' <.node-version)
pinned() { awk 'NF == 2 && $1 ~ /^[0-9a-f]+$/ && length($1) == 64 {print $2}' "$1" 2>/dev/null | sort | paste -sd ' ' -; }
for pins in "infra/docker/codeql.sha256:codeql-cli-binaries/v$cli/codeql-linux-arm64.zip codeql-cli-binaries/v$cli/codeql-linux64.zip" \
	"infra/docker/node.sha256:node/$node/node-$node-linux-arm64.tar.xz node/$node/node-$node-linux-x64.tar.xz"; do
	file=${pins%%:*}
	got=$(pinned "$file")
	if [ "$got" != "${pins#*:}" ]; then
		note "$file pins ${got:-nothing}, not ${pins#*:}; run scripts/pin-downloads.sh"
	fi
	grep -qF "$file" infra/docker/Dockerfile || note "infra/docker/Dockerfile does not check what it downloads against $file"
done
# A stage built from an earlier stage of the file is pinned by that stage's base.
while read -r base; do
	case "$base" in
	*@sha256:*) ;;
	*) note "infra/docker/Dockerfile starts from $base, which is not pinned by digest" ;;
	esac
done < <(awk '$1 == "FROM" {for (i = 2; i <= NF; i++) if ($i !~ /^--/) {if (!($i in stage)) print $i; break}}
              $1 == "FROM" && toupper($(NF-1)) == "AS" {stage[$NF] = 1}' infra/docker/Dockerfile 2>/dev/null)

# What the kind cluster runs beside ABOM is pinned by digest, and its PostgreSQL is the one the store's
# PostgreSQL tests run against.
while read -r file image; do
	case "$image" in
	*@sha256:*) ;;
	*) note "$file runs $image, which is not pinned by digest" ;;
	esac
done < <(grep -Ho 'image: *[^ ,}]*' infra/tests/kind/*.yaml infra/tests/kind/*/*.yaml 2>/dev/null | sed 's/:image: */ /')
tested=$(sed -n 's/^IMAGE = "postgres@\(sha256:[0-9a-f]*\)".*/\1/p' scripts/with-postgres.py)
kind_pg=$(sed -n 's/.*image: postgres:[^@]*@\(sha256:[0-9a-f]*\).*/\1/p' infra/tests/kind/deps.yaml)
if [ -z "$tested" ] || [ "$kind_pg" != "$tested" ]; then
	note "infra/tests/kind/deps.yaml runs PostgreSQL ${kind_pg:-unpinned}, but scripts/with-postgres.py tests against ${tested:-nothing}"
fi

# The monitoring stack's charts are vendored, so the chart renders where nothing can be fetched: each archive is
# the one its repository published, and Chart.yaml, Chart.lock and charts/ name the same versions.
chart=infra/k8s/helm/codeql-abom
pins="kube-prometheus-stack-94.2.0.tgz 5717fa4bc926902b60353bbf162201cb040f627ce7dd7286de6596327ad5301b
prometheus-postgres-exporter-8.3.0.tgz 6c0bdc6cbb104d0da8babd89748af20762813cfb015d38890759e5446ff99807
tempo-1.24.4.tgz f1f6e318d5bca3b5097cb676077796cdf8135beb2c1f71c4d14614ccf9b0081b"
while read -r archive sum; do
	got=$(shasum -a 256 "$chart/charts/$archive" 2>/dev/null | awk '{print $1}')
	[ "$got" = "$sum" ] || note "$chart/charts/$archive has SHA-256 ${got:-nothing}, not the pinned $sum"
done <<<"$pins"
# Each dependency a Chart.yaml or Chart.lock names, as its name, version and repository.
dependencies() {
	awk 'function flush() { if (name != "") print name, version, repository; name = version = repository = "" }
	     /^dependencies:/ {on = 1; next}
	     on && /^[^ -]/ {flush(); on = 0}
	     on && $1 == "-" {flush(); sub(/^ *- */, "")}
	     on && $1 == "name:" {name = $2}
	     on && $1 == "version:" {version = $2}
	     on && $1 == "repository:" {repository = $2}
	     END {flush()}' "$1" 2>/dev/null | sort
}
archives() { sed -E 's/^([^ ]+)-([0-9]+\.[0-9]+\.[0-9]+[^ ]*)\.tgz( .*)?$/\1 \2/' | sort; }
declared=$(dependencies "$chart/Chart.yaml")
locked=$(dependencies "$chart/Chart.lock")
vendored=$(find "$chart/charts" -name '*.tgz' -exec basename {} \; 2>/dev/null | archives)
if [ -z "$declared" ] || [ "$declared" != "$locked" ]; then
	note "$chart/Chart.lock locks $(paste -sd ';' - <<<"${locked:-nothing}"), but Chart.yaml declares $(paste -sd ';' - <<<"${declared:-nothing}")"
fi
for named in "charts/:$vendored" "check-versions' pins:$(archives <<<"$pins")"; do
	if [ "${named#*:}" != "$(awk '{print $1, $2}' <<<"$declared")" ]; then
		note "$chart/Chart.yaml declares $(awk '{print $1, $2}' <<<"$declared" | paste -sd ';' -), but ${named%%:*} holds $(paste -sd ';' - <<<"${named#*:}")"
	fi
done
# Every image a chart's values name is pinned by digest, whichever field its chart reads the digest from;
# check-chart finds each image the monitoring stack renders among ABOM's. A chart's own image is the one you
# build: ABOM's, and abom-sim's, which stress.sh builds where it runs and names.
# Each image's map is read as one line: a flow mapping and its continuation, or a block's keys.
images() {
	awk 'function close_from(d,   k) { for (k in maps) if (k + 0 >= d) { if (maps[k] ~ /repository:/) print maps[k]; delete maps[k] } }
	function count(s, brace,   t) { t = s; return gsub(brace, "", t) }
	/^[[:space:]]*(#.*)?$/ {next}
	{
		line = $0
		while (count(line, "[{]") > count(line, "[}]") && (getline more) > 0) line = line " " more
		match(line, /^ */)
		depth = RLENGTH
		close_from(depth + 1)
		if (depth == 0) top = line
		if (top ~ /^image:/) next
		if (line ~ /\{.*repository:/) {print line; next}
		maps[depth] = maps[depth] " " line
	}
	END {close_from(0)}' "$1" 2>/dev/null
}
[ -n "$(images "$chart/values.yaml")" ] || note "$chart/values.yaml names no image of the monitoring stack, so none is checked"
for values in "$chart/values.yaml" infra/k8s/helm/abom-sim/values.yaml; do
	while read -r repository; do
		note "$values runs $repository, which is not pinned by digest"
	done < <(images "$values" | grep -vE '(sha|digest|tag): *"?[^ ,}"]*[0-9a-f]{64}' | sed -E 's/.*repository: *([^ ,}]*).*/\1/')
done

# An authoring session's agent runs the Copilot CLI the docs install and the ql-mcp sessions start,
# and the image installs both from its lock, as resolved.
agent=infra/docker/authoring
copilot=$(sed -n 's/.*@github\/copilot@\([0-9][0-9.]*\).*/\1/p' docs/demo.md | sed -n 1p)
for want in "@github/copilot $copilot" "codeql-development-mcp-server $cli"; do
	read -r name version <<<"$want"
	declared=$(sed -n "s|.*\"$name\": \"\([^\"]*\)\".*|\1|p" "$agent/package.json" | sed -n 1p)
	if [ "$declared" != "$version" ]; then
		note "$agent/package.json installs $name ${declared:-nothing}, but ABOM runs $version"
	fi
	locked=$(awk -v key="\"node_modules/$name\": {" '$0 ~ key {found=1; next} found && /"version":/ {gsub(/[",]/, "", $2); print $2; exit}' "$agent/package-lock.json")
	if [ "$locked" != "$version" ]; then
		note "$agent/package-lock.json resolved $name ${locked:-nothing}, but ABOM runs $version"
	fi
done

# The query repository's workflows are copied out and locked there, so nothing here verifies them;
# each action they use is the one this repository's lock holds, so a copy starts from audited tags.
templates=(infra/qlaas-repo-template/workflows/*.yml infra/qlaas-repo-template/actions/*/action.yml)
[ -f "${templates[0]}" ] || note "infra/qlaas-repo-template/workflows holds no workflow to check"
while read -r file ref; do
	grep -qF "'$ref'" .github/workflows/actions.lock || note "$file uses $ref, which .github/workflows/actions.lock does not hold"
done < <(awk '$1 == "-" && $2 == "uses:" {print FILENAME, $3} $1 == "uses:" {print FILENAME, $2}' \
	"${templates[@]}" 2>/dev/null | grep -v ' \./')

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo "versions: consistent (CodeQL $cli, Go $toolchain)"
