"""Update the migration helper on a VPS already prepared for product bundles."""

import argparse
from pathlib import Path

from install_article_media_migration import install_reviewed_helper
from install_catalog_price_migration import MODULE
from install_product_bundles_migration import SERVER_SHA256

HELPER_SHA256 = "3cc628182ac6a3f4b799911a0596ffdada9ba77799471cbebf0f40c1882ae46f"
SAVED = MODULE + ".before-site-analytics"
PROOF = "site-analytics-migration.json"


def install(root):
    install_reviewed_helper(
        root, server_digest=SERVER_SHA256, helper_digest=HELPER_SHA256, saved_file=SAVED, proof_file=PROOF,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("/opt/skviderm"))
    install(parser.parse_args().root)
    print("Site analytics migration support installed")
