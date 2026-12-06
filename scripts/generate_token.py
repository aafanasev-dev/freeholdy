#!/usr/bin/env python3
"""
TRANSITION SHIM for the 2.x → 3.0 (Python → Go) upgrade.

Token management moved into the server binary:

  bin/freeholdy token generate --name "my_laptop"
  bin/freeholdy token generate --name "ci" --role guest --project myapp
  bin/freeholdy token list
  bin/freeholdy token revoke --id 2

This stdlib-only script forwards to it unchanged, because the 2.x update.sh revokes its
temporary token with `venv/bin/python scripts/generate_token.py revoke --id N` *after*
it has checked the 3.0 revision out. Remove in a release after 3.0.
"""

import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(ROOT, "bin", "freeholdy")

if not os.access(BIN, os.X_OK):
    sys.exit(f"❌  {BIN} not found — build it first:  bash {os.path.join(ROOT, 'build.sh')}")
os.chdir(ROOT)  # the binary reads .env and DATA_DIR relative to the install directory
os.execv(BIN, [BIN, "token", *sys.argv[1:]])
