#!/usr/bin/env bash
# Prints the game-limit lines for /etc/gambit/gambit.env, so the startup script
# (which rewrites that file at every boot and redeploy) keeps them instead of
# silently going back to the compose defaults.
#
#   limits-env.sh OLD_ENV_FILE KEY=METADATA_VALUE ...
#
# For each KEY, in this order:
#   1. the instance metadata value given on the command line, when it is set;
#   2. else the value the old env file already holds (a hand edit, or an
#      earlier metadata value that has since been removed);
#   3. else nothing: the default in docker-compose.prod.yaml applies.
# A value that is not valid for its key is ignored with a message on stderr,
# and the next source is tried. The file is read by systemd and compose, so
# only plain values pass. The old file is only read, never sourced.
set -euo pipefail

old="${1:?usage: limits-env.sh OLD_ENV_FILE KEY=VALUE ...}"
shift

valid() { # valid KEY VALUE
  case "$1" in
    GAMBIT_MAX_GAMES_PER_HOUR | GAMBIT_MAX_GAMES_PER_DAY) [[ "$2" =~ ^[0-9]+$ ]] ;;       # 0 = no cap
    GAMBIT_MAX_SPEND_PER_DAY) [[ "$2" =~ ^[0-9]+(\.[0-9]{1,2})?$ ]] ;;                    # dollars, 0 = no cap
    GAMBIT_PUBLIC_PLAY) [[ "$2" =~ ^(true|false)$ ]] ;;
    *) return 1 ;;
  esac
}

known() {
  case "$1" in
    GAMBIT_MAX_GAMES_PER_HOUR | GAMBIT_MAX_GAMES_PER_DAY | GAMBIT_MAX_SPEND_PER_DAY | GAMBIT_PUBLIC_PLAY) return 0 ;;
    *) return 1 ;;
  esac
}

previous() { # previous KEY: the last KEY=... line of the old file, if any
  [ -r "$old" ] || return 0
  grep -E "^$1=" "$old" | tail -n 1 | cut -d= -f2- || true
}

for pair in "$@"; do
  key="${pair%%=*}"
  value="${pair#*=}"
  if ! known "$key"; then
    echo "limits-env: unknown setting $key" >&2
    exit 1
  fi
  if [ -n "$value" ]; then
    if valid "$key" "$value"; then
      echo "$key=$value"
      continue
    fi
    echo "limits-env: ignoring metadata value for $key (not valid)" >&2
  fi
  value="$(previous "$key")"
  if [ -n "$value" ]; then
    if valid "$key" "$value"; then
      echo "$key=$value"
      continue
    fi
    echo "limits-env: ignoring the old $key in $old (not valid)" >&2
  fi
done
