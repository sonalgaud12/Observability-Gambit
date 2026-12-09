#!/usr/bin/env bash
# GCE startup script for the play VM (Debian 12). provision.sh sets it as instance
# metadata; it runs as root at every boot and is idempotent: the first boot
# installs Docker and the Ops Agent and clones the repo, later boots only
# refresh the checkout and the config. Reads its settings from instance metadata:
#
#   gambit-domain, gambit-repo, gambit-ref, grafana-cloud-endpoint, grafana-cloud-instance-id
#
# Optional attributes:
#
#   gambit-max-games-per-hour, gambit-max-games-per-day, gambit-max-spend-per-day,
#   gambit-public-play, gambit-faro-url
#
# The game limits (the first four) are kept across boots and redeploys: an
# attribute that is set wins; one that is not set keeps the value the env file
# already had (limits-env.sh); only when neither exists do the compose defaults
# in docker-compose.prod.yaml apply.
#
# Secrets are NOT here: fetch-secrets.sh reads them from Secret Manager when the
# gambit service starts.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive

md() { curl -fsS -H 'Metadata-Flavor: Google' "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1"; }
DOMAIN="$(md gambit-domain)"
REPO="$(md gambit-repo)"
REF="$(md gambit-ref)"
GC_ENDPOINT="$(md grafana-cloud-endpoint)"
GC_INSTANCE="$(md grafana-cloud-instance-id)"
# Optional: empty when the attribute is not set.
md_opt() { md "$1" 2>/dev/null || true; }
MAX_PER_HOUR="$(md_opt gambit-max-games-per-hour)"
MAX_PER_DAY="$(md_opt gambit-max-games-per-day)"
MAX_SPEND="$(md_opt gambit-max-spend-per-day)"
PUBLIC_PLAY="$(md_opt gambit-public-play)"
FARO_URL="$(md_opt gambit-faro-url)"

# --- Docker (from Docker's apt repository: compose v2 with `!override` support) ---
if ! command -v docker >/dev/null 2>&1; then
  apt-get update
  apt-get install -y --no-install-recommends ca-certificates curl git gnupg jq
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
    >/etc/apt/sources.list.d/docker.list
  apt-get update
  apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi
install -d /etc/docker
cat >/etc/docker/daemon.json <<'JSON'
{ "log-driver": "json-file", "log-opts": { "max-size": "10m", "max-file": "3" } }
JSON
systemctl enable --now docker

# --- Ops Agent: system metrics and logs to Cloud Monitoring / Logging ---
if ! systemctl list-unit-files | grep -q '^google-cloud-ops-agent'; then
  curl -fsS https://dl.google.com/cloudagents/add-google-cloud-ops-agent-repo.sh -o /tmp/add-ops-agent.sh
  bash /tmp/add-ops-agent.sh --also-install
fi

# --- the code, pinned to REF ---
if [ ! -d /opt/gambit/.git ]; then
  git clone "$REPO" /opt/gambit
fi
git -C /opt/gambit fetch --tags --quiet origin || echo "startup: fetch failed, keeping the current checkout"
git -C /opt/gambit checkout --quiet --detach "$REF"

# --- non-secret settings ---
# Written to a new file and moved into place, so the old one can still be read for
# the limits below and a failure never leaves half a file.
install -d -m 0755 /etc/gambit
env_new="$(mktemp /etc/gambit/.gambit.env.XXXXXX)"
cat >"$env_new" <<ENV
GAMBIT_DOMAIN=$DOMAIN
GRAFANA_CLOUD_OTLP_ENDPOINT=$GC_ENDPOINT
GRAFANA_CLOUD_INSTANCE_ID=$GC_INSTANCE
GAMBIT_RUN=cloud
ENV
# The game limits: metadata, else the value already in the env file, else the compose
# default. limits-env.sh validates each one (the file is read by systemd and compose).
/opt/gambit/deploy/gcp/limits-env.sh /etc/gambit/gambit.env \
  "GAMBIT_MAX_GAMES_PER_HOUR=$MAX_PER_HOUR" "GAMBIT_MAX_GAMES_PER_DAY=$MAX_PER_DAY" \
  "GAMBIT_MAX_SPEND_PER_DAY=$MAX_SPEND" "GAMBIT_PUBLIC_PLAY=$PUBLIC_PLAY" >>"$env_new"

# The Faro collector URL is public by design (every page load shows it), so metadata is fine.
# Only a plain https URL is accepted: the file is read by systemd and compose.
if [[ "$FARO_URL" =~ ^https://[A-Za-z0-9./_-]+$ ]]; then echo "GAMBIT_FARO_URL=$FARO_URL" >>"$env_new"; fi
chmod 0644 "$env_new"
mv -f "$env_new" /etc/gambit/gambit.env
echo "startup: limits in /etc/gambit/gambit.env:" $(grep -E '^GAMBIT_(MAX_|PUBLIC_PLAY)' /etc/gambit/gambit.env || echo "none set, compose defaults apply")

# --- the service ---
install -m 0644 /opt/gambit/deploy/gcp/gambit.service /etc/systemd/system/gambit.service
systemctl daemon-reload
systemctl enable gambit.service
systemctl restart gambit.service || echo "startup: gambit.service failed to start (secrets not added yet?): journalctl -u gambit"
