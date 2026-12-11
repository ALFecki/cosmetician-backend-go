"""Update the migration helper on a VPS already prepared for site analytics."""

import argparse
from pathlib import Path

from install_article_media_migration import install_reviewed_helper
from install_catalog_price_migration import MODULE
from install_product_bundles_migration import SERVER_SHA256

HELPER_SHA256 = "eb6a0b4218f2a592b16820040c17b6ffd6932e29270b6ad31ab619959426d473"
SAVED = MODULE + ".before-storefront-activity"
PROOF = "storefront-activity-migration.json"


def install(root):
    install_reviewed_helper(
        root, server_digest=SERVER_SHA256, helper_digest=HELPER_SHA256, saved_file=SAVED, proof_file=PROOF,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("/opt/skviderm"))
    install(parser.parse_args().root)
    print("Storefront activity migration support installed")
