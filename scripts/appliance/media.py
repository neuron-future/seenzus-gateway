"""Observed X2 geometries for read-only preflight. No boot authorizations."""
from dataclasses import dataclass

from .gpt import require


@dataclass(frozen=True)
class Medium:
    name: str
    controller: str
    card_type: str
    sectors: int
    sector: int = 512

    def check_disk(self, disk):
        controllers = [part for part in disk.parts if part.endswith(".mmc")]
        require(controllers == [self.controller] and
                (disk/"device/type").read_text().strip() == self.card_type and
                (disk/"removable").read_text().strip() == "0" and
                int((disk/"queue/logical_block_size").read_text()) == self.sector and
                int((disk/"size").read_text()) == self.sectors, "wrong Panther medium")


COMPATIBLE = ("panther,x2", "rockchip,rk3566")
TF = Medium("tf", "fe2b0000.mmc", "SD", 122138624)
EMMC = Medium("emmc", "fe310000.mmc", "MMC", 61071360)
OBSERVED = (TF, EMMC)


def for_board(board):
    if COMPATIBLE[0] not in board.compatible and board.controller not in {
            item.controller for item in OBSERVED}:
        return None
    require(board.compatible == COMPATIBLE and board.arch == "arm64", "unexpected Panther board")
    target, = [item for item in OBSERVED if item.controller == board.controller
               and board.sector == item.sector]
    return target
