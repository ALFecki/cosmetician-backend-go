"""Update the migration helper on a VPS already prepared for article media."""

import argparse
from pathlib import Path

from install_article_media_migration import install_reviewed_helper
from install_catalog_price_migration import MODULE

SERVER_SHA256 = "649f3a1bf657de1c0832f584387aa2ec389856e500165423878d90450eecdb29"
HELPER_SHA256 = "f94353a087f171159804ea7be50fb7bc29b4d30c2a6743114c818b0d4ede58d1"
SAVED = MODULE + ".before-product-collections"
PROOF = "product-collections-migration.json"


def install(root):
    install_reviewed_helper(
        root, server_digest=SERVER_SHA256, helper_digest=HELPER_SHA256, saved_file=SAVED, proof_file=PROOF,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("/opt/skviderm"))
    install(parser.parse_args().root)
    print("Product collections migration support installed")
