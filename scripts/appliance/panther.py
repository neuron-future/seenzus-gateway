"""Panther-specific offline kit adapter. No default executor."""
import json

from .firstboot import STAGE
from .gpt import require

TARGET = "seenzus-gateway-engine:2026.12.2"
ARCHIVE = "/opt/seenzus/seenzus-gateway-engine-2026.12.2-arm64.tar.gz"


def stage_tag(engine):
    return "seenzus-gateway-panther-stage:" + engine.image_id[7:]


class PantherKit:
    """run takes argv, fails on nonzero exit and returns stdout as text.

    The host verifies the immutable kit mount, stage, Docker context and
    absence of external network before entering the firstboot state machine.
    """

    def __init__(self, run):
        self.run = run

    def inspect(self, tag):
        ids = self.run("docker", "image", "ls", "--no-trunc", "--quiet", tag).split()
        if not ids:
            return None
        image, = json.loads(self.run("docker", "image", "inspect", tag))
        require(ids == [image["Id"]] and (image["Os"], image["Architecture"]) ==
                ("linux", "arm64"), "engine identity")
        return image["Id"], tuple(image["RootFS"]["Layers"])

    def images(self, engine):
        return self.inspect(TARGET), self.inspect(stage_tag(engine))

    def load_local(self, engine, stage):
        require(stage == STAGE and self.images(engine) == (None, None), "unexpected stage")
        self.run("docker", "load", "--input", ARCHIVE)

    def tag_local(self, engine):
        require(self.images(engine) == (None, (engine.image_id, engine.layers)), "tag conflict")
        self.run("docker", "image", "tag", engine.image_id, TARGET)

    def install_preloaded(self, image):
        self.run("sh", "/opt/seenzus/deploy/panther-x2/install-panther-x2.sh", "--yes",
                 "--binary-path", "/opt/seenzus/seenzus-gateway", "--sha256", image.binary,
                 "--firstboot-preloaded-id", image.engine.image_id,
                 "--firstboot-layers", ",".join(image.engine.layers))
