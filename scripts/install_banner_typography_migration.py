"""Update the migration helper on a VPS already prepared for product collections."""

import argparse
from pathlib import Path

from install_article_media_migration import install_reviewed_helper
from install_catalog_price_migration import MODULE
from install_product_collections_migration import SERVER_SHA256

HELPER_SHA256 = "2627879377b30b971be38d2538ff118937c63034f349293f57f72f2b3c4b1ede"
SAVED = MODULE + ".before-banner-typography"
PROOF = "banner-typography-migration.json"


def install(root):
    install_reviewed_helper(
        root, server_digest=SERVER_SHA256, helper_digest=HELPER_SHA256, saved_file=SAVED, proof_file=PROOF,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("/opt/skviderm"))
    install(parser.parse_args().root)
    print("Banner typography migration support installed")
