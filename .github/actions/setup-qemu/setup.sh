#!/usr/bin/env bash
set -euo pipefail

action_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

iidfile="$(mktemp)"
image_id=""
cleanup() {
  rm -f "${iidfile}"
  if [ -n "${image_id}" ]; then
    docker rmi -f "${image_id}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

DOCKER_BUILDKIT=1 docker build \
  --iidfile="${iidfile}" \
  --build-arg "QEMU_RESERVED_VA=${QEMU_RESERVED_VA:-0x1000000000}" \
  "${action_dir}"
image_id="$(<"${iidfile}")"

status_json="$(docker run --rm --privileged "${image_id}" --uninstall arm64 --install all)"
printf '%s\n' "${status_json}"

if ! jq -e '.supported | index("linux/arm64") != null' <<<"${status_json}" >/dev/null; then
  echo "::error::linux/arm64 is not reported as supported after registering qemu-aarch64 wrapper"
  exit 1
fi
