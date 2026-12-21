#!/bin/sh
# Open an enrollment invitation and put its link on THIS Mac's clipboard,
# never on the screen (README.md, "The one-time enrollment"). Run it on the
# operator's own Mac, interactively:
#   sh deploy/central-hub/invite.sh <app>
# It runs admin.sh invite inside the machine, keeps only a line shaped as the
# link, copies it with pbcopy and prints one fixed line. No link reaches a
# terminal, a transcript or a log; clear the clipboard after pasting it into
# the one message that carries it.
set -eu
app=${1:?usage: invite.sh <app>}
if [ ! -t 0 ]; then
  echo "run it interactively" >&2
  exit 2
fi
link=$(fly ssh console --app "$app" -C '/opt/central-hub/admin.sh invite' 2>/dev/null | tr -d '\r' |
  grep -E '^https://[A-Za-z0-9.-]+/enter#[A-Za-z0-9_-]{43}$' | head -n 1 || true)
if [ -z "$link" ]; then
  echo "no invitation link came back (already enrolled, or the machine did not answer); nothing copied" >&2
  exit 1
fi
printf '%s' "$link" | pbcopy
link=
echo "single-use link copied to the clipboard; it expires in 30 minutes; clear the clipboard after pasting it"
