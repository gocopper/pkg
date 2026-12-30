#!/bin/sh
# Finds which commit is on GitHub's main, the one place this module is published (go get
# github.com/gocopper/pkg@main), and writes it to build/main.commit. It only reads; it publishes
# nothing.
set -eu
cd "$(dirname "$0")/.."

commit=$(GIT_TERMINAL_PROMPT=0 git ls-remote https://github.com/gocopper/pkg refs/heads/main | cut -f1)
if [ -z "$commit" ]; then
	echo "seen-build: could not read the commit on GitHub's main" >&2
	exit 1
fi

mkdir -p build
echo '*' >build/.gitignore
echo "$commit" >build/main.commit.new
mv build/main.commit.new build/main.commit
echo "main is at $commit"
