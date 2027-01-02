#!/bin/bash
# Node-RED with its dashboard and the Node.js that it needs: Debian's is too old for
# Node-RED 5. The server puts this archive into the container of its Node-RED.
# node-red/package-lock.json has the checksum of every package. To take newer ones,
# change node-red/package.json and run "npm install --package-lock-only" there.
. "$(dirname "$0")/common.sh"
NODE=24.24.0
SUM=dde10a3a9dc4b3a942ecd0aef322dd9ed3ad869eebe7988cfba8101efd6ea937
b="$WORK/node-red"; rm -rf "${WORK:?}/node-red"; mkdir -p "$b/node" "$b/node-red"
curl -fsSL --retry 3 -o "$b/node.tar.gz" "https://nodejs.org/dist/v$NODE/node-v$NODE-linux-x64.tar.gz"
echo "$SUM  $b/node.tar.gz" | sha256sum -c -
tar -xzf "$b/node.tar.gz" -C "$b/node" --strip-components=1 --no-same-owner
cp "$HERE"/node-red/package.json "$HERE"/node-red/package-lock.json "$b/node-red/"
(cd "$b/node-red" && HOME=$b PATH="$b/node/bin:$PATH" npm ci --omit=dev --ignore-scripts --no-audit --no-fund)
# Nobody needs these in the container.
find "$b/node-red/node_modules" \( -name '*.map' -o -name '*.d.ts' \) -type f -delete
install -D -m 755 "$b/node/bin/node" "$b/node-red/bin/node"
cp "$b/node/LICENSE" "$b/node-red/bin/LICENSE"
"$b/node-red/bin/node" -e 'console.log("Node-RED", require(process.argv[1]).version)' "$b/node-red/node_modules/node-red/package.json"
tar -C "$b" --sort=name --owner=0 --group=0 --numeric-owner -czf "$b/node-red.tar.gz" node-red
ls -l "$b/node-red.tar.gz"
