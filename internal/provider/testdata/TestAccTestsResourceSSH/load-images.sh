#!/bin/sh

# Runs in the sandbox the ssh driver starts with load_images_over_ssh, the
# way the GH200 GPU canary does: it reads the image under test's ref from
# IMAGES, then inspects and runs it through the host's Docker socket. Any
# ref the daemon doesn't have fails here, since the daemon can't pull.

set -eu

# IMAGES is compact JSON, and ref is the last field of each image.
ref=$(printf '%s' "$IMAGES" | sed -n 's/.*"canary":{[^}]*"ref":"\([^"]*\)".*/\1/p')
if [ -z "$ref" ]; then
  echo "no canary ref in IMAGES: $IMAGES" >&2
  exit 1
fi
echo "IMAGES canary ref: $ref"

docker image inspect --format 'found {{.Os}}/{{.Architecture}} {{.Id}}' "$ref"
docker run --rm --pull=never --label "$IMAGETEST_RUN_LABEL=$IMAGETEST_RUN" "$ref" echo "the image under test ran"

# The daemon has no egress: a pull from a listener in the test process
# fails, and the test checks the listener saw no connection.
if docker pull "$EGRESS_CANARY"; then
  echo "the daemon pulled $EGRESS_CANARY: it has egress" >&2
  exit 1
fi
echo "the daemon could not pull $EGRESS_CANARY"
