"""Read the complete public OCI graph by digest, without Docker or local caches."""
import hashlib
import json
import os
from pathlib import Path
import re
import sys
from urllib.parse import urlencode, urlsplit
from urllib.request import build_opener, HTTPRedirectHandler, ProxyHandler, Request

NAME = "neuron-future/seenzus-gateway-engine"
PREFIX = "ghcr.io/" + NAME + "@"
API = "https://ghcr.io/v2/" + NAME + "/"
TOKEN = "https://ghcr.io/token?" + urlencode({"service": "ghcr.io", "scope": "repository:" + NAME + ":pull"})
INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LIMIT = 8 << 20


def require(ok):
    if not ok:
        raise ValueError("Unverifiable public engine")


class BlobRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        # Never forward the anonymous pull ticket, including to the blob CDN.
        target = urlsplit(newurl)
        require(req.full_url.startswith(API + "blobs/") and target.scheme == "https" and
                target.username is None and target.port in (None, 443) and
                target.hostname.endswith(".githubusercontent.com"))
        return Request(newurl, headers={"Cache-Control": "no-cache"})


def verify(image):
    require(image.startswith(PREFIX) and re.fullmatch(r"sha256:[0-9a-f]{64}", image[len(PREFIX):]))
    opener = build_opener(ProxyHandler({}), BlobRedirect())
    # Obtain only an anonymous, pull-scoped registry challenge response.
    with opener.open(Request(TOKEN, headers={"Cache-Control": "no-cache"}), timeout=30) as stream:
        require(stream.status == 200)
        data = stream.read(65537)
        require(len(data) <= 65536)
        ticket = json.loads(data)["token"]
        require(isinstance(ticket, str) and ticket and not any(c.isspace() for c in ticket))

    def fetch(kind, digest, media, size=None, *, layer=False):
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", digest))
        if size is not None:
            require(type(size) is int and 0 < size <= (16 << 30 if layer else LIMIT))
        request = Request(API + kind + "/" + digest,
                          headers={"Accept": media, "Cache-Control": "no-cache", "Accept-Encoding": "identity"})
        request.add_unredirected_header("Authorization", "Bearer " + ticket)
        total, h, raw = 0, hashlib.sha256(), bytearray()
        with opener.open(request, timeout=90) as stream:
            require(stream.status == 200)
            while chunk := stream.read(1 << 20):
                total += len(chunk)
                require(total <= (size if size is not None else LIMIT))
                h.update(chunk)
                if not layer:
                    raw.extend(chunk)
        require("sha256:" + h.hexdigest() == digest and (size is None or total == size))
        if not layer:
            return json.loads(raw)

    def child(desc, media, kind="blobs", *, layer=False):
        require(desc["mediaType"] == media and type(desc["size"]) is int)
        return fetch(kind, desc["digest"], media if kind == "manifests" else "application/octet-stream", desc["size"], layer=layer)

    index = fetch("manifests", image[len(PREFIX):], INDEX)
    require(index["schemaVersion"] == 2 and index["mediaType"] == INDEX and len(index["manifests"]) == 2)
    remaining = {"amd64", "arm64"}
    for desc in index["manifests"]:
        platform = desc["platform"]
        arch = platform["architecture"]
        require(platform["os"] == "linux" and arch in remaining)
        remaining.remove(arch)
        manifest = child(desc, MANIFEST, "manifests")
        require(manifest["schemaVersion"] == 2 and manifest["mediaType"] == MANIFEST)
        config = child(manifest["config"], CONFIG)
        require(config["os"] == "linux" and config["architecture"] == arch)
        require(isinstance(manifest["layers"], list) and manifest["layers"])
        for layer in manifest["layers"]:
            require(layer["mediaType"] in {"application/vnd.oci.image.layer.v1.tar" + suffix
                                           for suffix in ("", "+gzip", "+zstd")})
            child(layer, layer["mediaType"], layer=True)
    require(not remaining)


def main(argv):
    try:
        require(sys.flags.isolated and sys.flags.no_site and len(argv) in (1, 2))
        # CPython may add LC_CTYPE when the caller supplies an empty environment.
        require(set(os.environ) <= {"LC_CTYPE"})
        image = argv[0]
        if len(argv) == 2:
            require(argv[1] == "--batch")
            for name in ("manifest.json", "ota-manifest.json"):
                require(json.loads((Path("output/m3/release") / name).read_bytes())["engine_image"] == image)
        verify(image)
    except Exception:
        # HTTP errors and redirect locations can contain signed query strings.
        sys.exit("Anonymous engine download failed. Check GHCR public pull access, connectivity and both "
                 "platforms against the sealed batch. Retry that batch without changing tags or visibility.")
    print("Anonymous engine index, both Linux manifests, configs and all layers verified.")


if __name__ == "__main__":
    main(sys.argv[1:])
