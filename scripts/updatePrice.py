"""Refresh the compact, offline catalog used by new installations."""
import hashlib
import json
from pathlib import Path
import urllib.request

SOURCE = "https://raw.githubusercontent.com/Wei-Shaw/model-price-repo/main/model_prices_and_context_window"
DEST = Path(__file__).resolve().parents[1] / "internal/price/catalog.json"


def download(extension):
    with urllib.request.urlopen(SOURCE + extension, timeout=30) as response:
        limit = 1024 if extension == ".sha256" else 16 * 1024 * 1024
        data = response.read(limit + 1)
        if len(data) > limit:
            raise ValueError("Unexpected pricing response size")
        return data


def update():
    checksum = download(".sha256").decode().split()
    if not checksum or len(checksum[0]) != 64:
        raise ValueError("Invalid catalog checksum")
    expected = checksum[0].lower()
    body = download(".json")
    if hashlib.sha256(body).hexdigest() != expected:
        raise ValueError("Catalog checksum mismatch")
    entries = {}
    source = json.loads(body)
    if not isinstance(source, dict):
        raise ValueError("Invalid price catalog")
    for name, item in source.items():
        if not isinstance(item, dict):
            raise ValueError(f"Invalid price entry {name}")
        fields = {
            key: value
            for key, value in item.items()
            if key in ("alias_of", "litellm_provider", "off_peak_pricing")
            or key.startswith(("long_context_", "input_cost_per_token", "output_cost_per_token",
                               "cache_creation_input_token_cost", "cache_read_input_token_cost",
                               "input_cost_per_image_token", "output_cost_per_image_token", "cache_read_input_image_token_cost"))
            and not key.endswith(("_batches", "_decisions"))
        }
        if any(key in fields for key in ("alias_of", "input_cost_per_token", "output_cost_per_token")):
            entries[name] = fields
    if len(entries) < 100:
        raise ValueError("Missing or incomplete pricing data")
    rows = [json.dumps(name) + ":" + json.dumps(fields, sort_keys=True, separators=(",", ":"))
            for name, fields in sorted(entries.items())]
    tmp = DEST.with_suffix(".tmp")
    with tmp.open("w", encoding="utf-8", newline="\n") as file:
        file.write("{\n" + ",\n".join(rows) + "\n}\n")
    tmp.replace(DEST)
    print(f"Updated {len(rows)} model prices")


if __name__ == "__main__":
    try:
        update()
    except (OSError, ValueError) as exc:
        if not DEST.is_file():
            raise
        print(f"Using the existing offline catalog ({exc})")
