"""Python runs this at startup when bench/hostenc is on PYTHONPATH.

With JAILOC_HOSTENC set (see jailoc_hostenc.py), it swaps pixelflux's
ScreenCapture before Selkies imports it. Any failure is logged and leaves
Selkies on stock pixelflux.
"""

import os

if os.environ.get("JAILOC_HOSTENC"):
    # Only this process: Python helpers Selkies starts keep stock pixelflux.
    mode = os.environ.pop("JAILOC_HOSTENC")
    try:
        import jailoc_hostenc

        jailoc_hostenc.install(mode)
    except Exception as err:  # never keep Selkies from starting
        import sys

        print(f"jailoc_hostenc: not installed: {err!r}", file=sys.stderr)
