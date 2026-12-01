"""Run the bundled Selkies 2.2.1 clipboard codec in the page, without a worker."""

import json
from pathlib import Path


def patch(bundle):
    # The pinned bundle embeds the worker source as a JSON string. Keep its
    # message handler verbatim and give it a private self instead of a Worker.
    start = 'var Tn="const e=32768,t=5381;'
    bridge = "var On=class{constructor(){this.worker=null"
    worker_factory = ",En=typeof self<`u`&&self.Blob&&new Blob("
    if bundle.count(start) != 1 or bundle.count(bridge) != 1:
        raise ValueError("Selkies 2.2.1 clipboard bundle layout changed")
    offset = bundle.index(start)
    source, size = json.JSONDecoder().raw_decode(bundle[offset + len("var Tn=") :])
    end = offset + len("var Tn=") + size
    if not bundle.startswith(worker_factory, end) or "self.onmessage=" not in source:
        raise ValueError("Selkies 2.2.1 clipboard worker layout changed")

    adapter = (
        """
function Dn() {
    let active = true;
    const self = {postMessage: data => client.onmessage({data})};
    const client = {
        onmessage: null,
        postMessage(data) {
            queueMicrotask(() => { if (active) self.onmessage({data}); });
        },
        terminate() { active = false; },
    };
    (() => {
"""
        + source
        + """
    })();
    return client;
}
"""
    )
    return bundle[:offset] + adapter + bundle[bundle.index(bridge, end) :]


if __name__ == "__main__":
    import sys

    paths = (
        [Path(sys.argv[1])]
        if len(sys.argv) == 2
        else list(
            Path("/opt/selkies/lib").glob(
                "python*/site-packages/selkies/selkies_web/selkies-core.js"
            )
        )
    )
    if len(paths) != 1:
        sys.exit("expected exactly one Selkies clipboard bundle")
    path = paths[0]
    path.write_text(patch(path.read_text(encoding="utf-8")), encoding="utf-8")
