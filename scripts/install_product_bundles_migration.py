"""Update the migration helper on a VPS already prepared for banner typography."""

import argparse
from pathlib import Path

from install_article_media_migration import install_reviewed_helper
from install_banner_typography_migration import SERVER_SHA256
from install_catalog_price_migration import MODULE

HELPER_SHA256 = "173bf41630205f9b5f92af8d8f7c2fc602fd3b6d05c7bb250c35b68eab59ff6e"
SAVED = MODULE + ".before-product-bundles"
PROOF = "product-bundles-migration.json"


def install(root):
    install_reviewed_helper(
        root, server_digest=SERVER_SHA256, helper_digest=HELPER_SHA256, saved_file=SAVED, proof_file=PROOF,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("/opt/skviderm"))
    install(parser.parse_args().root)
    print("Product bundles migration support installed")
