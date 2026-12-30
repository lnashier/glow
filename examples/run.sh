#!/usr/bin/env bash
#
# Builds and runs the examples, and checks that they exit cleanly.
# Examples that don't finish on their own are told to stop after a few seconds.
#
# Usage:
#   examples/run.sh             run all the examples
#   examples/run.sh <dir>...    run the given examples
#
# Examples that need a server are skipped unless the variable with its address is set, see needs.

set -u

interval=3 # seconds between the stop signals, some examples run more than one session
limit=30   # seconds for an example to finish

# needs prints the name of the variable that an example needs.
needs() {
	case $(basename "$1") in
	postgres) echo DATABASE_URL ;;
	sqs) echo SQS_ENDPOINT ;;
	kafka) echo KAFKA_BROKERS ;;
	esac
}

run() {
	local dir=$1 tmp pid code=0 begin next now result=ok need
	tmp=$(mktemp -d)

	need=$(needs "$(cd "$dir" && pwd)")
	if [[ -n $need && -z ${!need-} ]]; then
		echo "skip  $dir: needs a server in $need, see its README.md"
		rm -rf "$tmp"
		return
	fi

	if ! (cd "$dir" && go vet . && go build -o "$tmp/example" .) >"$tmp/log" 2>&1; then
		result="build failed"
	else
		(cd "$dir" && exec "$tmp/example") >"$tmp/log" 2>&1 &
		pid=$!
		begin=$SECONDS
		next=$interval
		while kill -0 "$pid" 2>/dev/null; do
			now=$((SECONDS - begin))
			if ((now >= limit)); then
				kill -KILL "$pid" 2>/dev/null
				result="did not stop in ${limit}s"
				break
			fi
			if ((now >= next)); then
				kill -TERM "$pid" 2>/dev/null
				next=$((next + interval))
			fi
			sleep 0.1
		done
		wait "$pid" 2>/dev/null || code=$?
		if [[ $result == ok && $code -ne 0 ]]; then
			result="exit code $code"
		fi
	fi

	if [[ $result == ok ]]; then
		echo "ok    $dir"
	else
		echo "FAIL  $dir: $result"
		tail -n 20 "$tmp/log" | cut -c1-300 | sed 's/^/      /'
	fi
	rm -rf "$tmp"
	[[ $result == ok ]]
}

if [[ ${1-} == --one ]]; then
	run "$2"
	exit
fi

if (($# == 0)); then
	cd "$(dirname "$0")" || exit 1
	self=./run.sh
	list() { find . -name go.mod -not -path '*/tmp/*' -exec dirname {} \; | sort; }
else
	self=$0
	dirs=("$@")
	list() { printf '%s\n' "${dirs[@]}"; }
fi

# a few at a time, most of them are just waiting
if list | xargs -P 4 -n 1 bash "$self" --one; then
	echo "All examples passed"
else
	echo "Some examples failed"
	exit 1
fi
