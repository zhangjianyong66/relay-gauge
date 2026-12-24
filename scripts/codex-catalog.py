"""Rebuild or verify the audited Codex client metadata, never the route list."""

import argparse
import hashlib
import json
from pathlib import Path
from urllib.request import urlopen


OUT = Path(__file__).resolve().parents[1] / 'internal/responses/catalog/astra.json'
SOURCE = 'https://raw.githubusercontent.com/openai/codex/rust-v{}/codex-rs/models-manager/models.json'
SHA256 = '46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb'
VERSIONS = ('0.179.0', '0.180.0')
FIELDS = (
    'model_messages', 'tool_mode', 'apply_patch_tool_type', 'multi_agent_version',
    'node_repl_auto_review_required', 'support_verbosity', 'supports_image_detail_original',
    'include_skills_usage_instructions', 'include_plugin_usage_instructions',
    'include_apps_usage_instructions', 'shell_type', 'context_window', 'max_context_window',
    'truncation_policy',
)


def build(directory):
    # These tags have identical catalog bytes. Split the snapshot before adding a divergent tag.
    for version in VERSIONS:
        if directory:
            raw = (directory / f'{version}.json').read_bytes()
        else:
            with urlopen(SOURCE.format(version), timeout=30) as response:
                raw = response.read()
        digest = hashlib.sha256(raw).hexdigest()
        if digest != SHA256:
            raise SystemExit(f'{version}: review changed source SHA-256 {digest}')
    model, = [m for m in json.loads(raw)['models'] if m['slug'] == 'gpt-6.3-astra']
    fields = {key: model[key] for key in FIELDS}
    fields['experimental_supported_tools'] = [
        name for name in model['experimental_supported_tools'] if name == 'multi_agent_v2_in_code_mode'
    ]
    return {'versions': VERSIONS, 'source_sha256': SHA256, 'fields': fields}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-dir', type=Path, help='offline directory containing <version>.json')
    parser.add_argument('--write', action='store_true', help='replace checked-in snapshot')
    args = parser.parse_args()
    snapshot = json.dumps(build(args.source_dir), indent=2, ensure_ascii=False) + '\n'
    if args.write:
        OUT.write_text(snapshot, encoding='utf-8')
    elif OUT.read_text(encoding='utf-8') != snapshot:
        raise SystemExit('Catalog mismatch; review --write and git diff')
    print('Astra snapshot SHA-256:', hashlib.sha256(snapshot.encode()).hexdigest())
