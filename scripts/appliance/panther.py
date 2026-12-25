"""Panther-specific offline kit adapter. No default executor."""
import json

from .firstboot import STAGE
from .gpt import require
from .oci import stage_name

TARGET = "seenzus-gateway-engine:2026.12.2"
ARCHIVE = "/opt/seenzus/seenzus-gateway-engine-2026.12.2-arm64.tar.gz"
RELEASE_ARCHIVE = "/opt/seenzus/engine.oci.tar"


def stage_tag(engine):
    if engine.release:
        return stage_name(engine.release)
    return "seenzus-gateway-panther-stage:" + engine.image_id[7:]


class PantherKit:
    """run takes argv, fails on nonzero exit and returns stdout as text.

    The host verifies the immutable kit mount, stage, Docker context and
    absence of external network before entering the firstboot state machine.
    """

    def __init__(self, run, arch="arm64"):
        require(arch in ("arm64", "amd64"), "unsupported platform")
        self.arch = arch
        self.run = run

    def inspect(self, tag, engine):
        if tag != engine.release:
            ids = self.run("docker", "image", "ls", "--no-trunc", "--quiet", tag).split()
            if not ids:
                return None
            require(ids == [engine.runtime_id], "unexpected tag ID")
        image, = json.loads(self.run("docker", "image", "inspect", tag))
        require(image["Id"] == engine.runtime_id and (image["Os"], image["Architecture"]) ==
                ("linux", self.arch), "engine identity")
        if engine.release:
            refs = image.get("RepoDigests")
            require(isinstance(refs, list) and engine.release in refs, "missing repository digest")
        require(tuple(image["RootFS"]["Layers"]) == engine.layers, "layer conflict")
        return image["Id"], tuple(image["RootFS"]["Layers"])

    def images(self, engine):
        target = self.inspect(TARGET, engine)
        stage = self.inspect(stage_tag(engine), engine)
        if engine.release and (target or stage):
            require(self.inspect(engine.release, engine) == (target or stage), "release mismatch")
        return target, stage

    def load_local(self, engine, stage):
        require(stage == STAGE and self.images(engine) == (None, None), "unexpected stage")
        self.run("docker", "load", "--input", RELEASE_ARCHIVE if engine.release else ARCHIVE)

    def tag_local(self, engine):
        require(self.images(engine) == (None, (engine.runtime_id, engine.layers)), "tag conflict")
        self.run("docker", "image", "tag", engine.release or engine.image_id, TARGET)

    def install_preloaded(self, image):
        selection = ()
        if image.engine.release:
            selection = ("--firstboot-release", image.engine.release)
        self.run("sh", "/opt/seenzus/deploy/panther-x2/install-panther-x2.sh", "--yes",
                 "--skip-host-tuning",
                 "--binary-path", "/opt/seenzus/seenzus-gateway", "--sha256", image.binary,
                 "--firstboot-preloaded-id", image.engine.runtime_id,
                 "--firstboot-layers", ",".join(image.engine.layers), *selection)
