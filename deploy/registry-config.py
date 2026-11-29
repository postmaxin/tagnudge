#!/usr/bin/env python3
"""Reads the zot "cluster" account password on stdin and writes a docker
config.json for the registry given as argv[1] to stdout. It never writes the
password anywhere else; pipe stdout straight into `kubectl create secret`.

    kubectl -n oci get secret zot-machine-accounts -o jsonpath='{.data.cluster-password}' \
      | base64 -d | python3 registry-config.py oci.crackerjack.net \
      | kubectl -n tagnudge create secret generic tagnudge-registry --from-file=config.json=/dev/stdin
"""
import base64
import json
import sys

if len(sys.argv) != 2:
    sys.exit("usage: registry-config.py REGISTRY < password")
password = sys.stdin.read().strip()
if not password:
    sys.exit("empty password on stdin")
auth = base64.b64encode(f"cluster:{password}".encode()).decode()
json.dump({"auths": {sys.argv[1]: {"auth": auth}}}, sys.stdout)
