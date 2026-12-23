#!/usr/bin/env python3
"""Merge reviewed CMP-003 boundary evidence into a diagnostic route snapshot.

No database access. No repair. Reachable calls and inferred defaults never
upgrade a route to tested acceptance; listed evidence has an explicit scope.
"""
import argparse
import collections
import hashlib
import json
import pathlib
import subprocess

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--inference', required=True, type=pathlib.Path)
parser.add_argument('--output', required=True, type=pathlib.Path)
parser.add_argument('--repo', required=True, type=pathlib.Path)
parser.add_argument('--supplement-route-ledger', action='append', default=[], type=pathlib.Path,
                    help='Optional per-route sibling evidence; shared-wrapper evidence stays a separate unverified condition.')
args = parser.parse_args()
report = json.loads(args.inference.read_text())
def load_evidence(path):
    data = json.loads(path.read_text(encoding="utf8"))
    if data["version"] != 1:
        raise ValueError("Unexpected evidence version")
    reviewed = {}
    for row in data["entries"]:
        if not isinstance(row["handlers"], list) or not row["handlers"]:
            raise ValueError("Missing handler list")
        proof = {k: row[k] for k in ("commit", "evidence", "scope")}
        if not all(isinstance(v, str) and v.strip() for v in proof.values()):
            raise ValueError("Incomplete evidence")
        for name in row["handlers"]:
            if not name.isidentifier() or name in reviewed:
                raise ValueError("Duplicate or invalid handler " + name)
            reviewed[name] = proof
    return reviewed


reviewed = load_evidence(pathlib.Path(__file__).with_name("evidence.v1.json"))
supplemental = {}
for path in args.supplement_route_ledger:
    for row in json.loads(path.read_text()).get('routes', []):
        if row.get('pattern') in supplemental:
            raise ValueError('duplicate supplemental route: ' + row['pattern'])
        supplemental[row['pattern']] = dict(row, ledger=str(path))

existing_fact_handlers = {'contentLanguageSettings', 'createCatalogResource', 'catalogTags', 'catalogTagDetail', 'createCatalogRecipeType', 'catalogRecipeTypeDetail', 'createCatalogRecipe', 'catalogRecipeDetail', 'catalogRecipeTemplates', 'catalogRecipeTemplateDetail', 'updateCatalogEntityContent', 'ownedSkinContent', 'ownedBlueprintContent', 'modContentResources', 'modContentResource', 'modContentVersions', 'modContentVersion', 'modContentTemplates', 'modContentTemplate', 'modContentSections', 'deleteModContentSection', 'modContentSectionLayout'}
counts = collections.Counter()
for route in report['routes']:
    handler = route['handler']
    sibling = supplemental.get(route['pattern'])
    if sibling:
        route['related_sibling_evidence'] = sibling
    if sibling and handler not in reviewed:
        route['reviewed_disposition'] = sibling['disposition']
        route['reviewed_evidence'] = sibling
        route['remaining_condition'] = 'Sibling named scope only; shared-wrapper branches still require exact owner evidence and final fixed-combination regression.'
    elif handler == 'probeMinecraftServer':
        route['reviewed_disposition'] = 'EXPLICIT_SKIP_READ_ONLY_PROBE_NO_NEW_REWARD_POLICY'
        route['remaining_condition'] = 'Successful endpoint explicitly skips activity, probes network and checks duplicates only; this is source characterization, not a new product behavior or browser acceptance.'
    elif handler in reviewed:
        route['reviewed_disposition'] = 'ATOMIC_AT_LISTED_TESTED_SCOPES_REQUIRES_FINAL_FIXED_COMBINATION_REGRESSION'
        route['reviewed_evidence'] = reviewed[handler]
    elif handler in {'commentWatch', 'commentWatchItem'}:
        route['reviewed_disposition'] = 'EXPLICIT_SKIP_PRIVATE_USER_STATE_NO_NEW_REWARD_POLICY'
        route['remaining_condition'] = 'Production handler unconditionally skips request activity at entry; preserve private watch state policy instead of inventing activity or rewards.'
    elif handler in existing_fact_handlers:
        route['reviewed_disposition'] = 'EXISTING_ACTIVITY_FACT_IN_BUSINESS_TRANSACTION_PROGRESSION_POLICY_SEPARATE'
        route['remaining_condition'] = 'Verify specific HTTP branch and historical progression contract; do not create duplicate intent merely because immutable fact has no outbox row.'
    elif route['default_classification'].startswith('INTENTIONAL_'):
        route['reviewed_disposition'] = 'INTENTIONAL_HIGH_FREQUENCY_DEFAULT_EXCLUSION'
        route['remaining_condition'] = 'Check explicit annotations before concluding no activity; not product acceptance.'
    elif not route['default_activity_valid']:
        route['reviewed_disposition'] = 'NO_DEFAULT_EVENT_CHECK_EXPLICIT_ANNOTATION_DYNAMIC_DISPATCH'
        route['remaining_condition'] = 'No new rewards authorized by this observation; inspect concrete kind and branch annotations.'
    elif route['static_reachable_atomic_functions'] or route['static_reachable_activity_fact_functions']:
        route['reviewed_disposition'] = 'STATIC_ATOMIC_REACHABILITY_ONLY_BRANCH_UNVERIFIED'
        route['remaining_condition'] = 'Inspect every successful branch; actual fault and postcondition evidence needed.'
    else:
        route['reviewed_disposition'] = 'OPEN_BUSINESS_OR_TRANSIENT_BOUNDARY_REVIEW'
        route['remaining_condition'] = 'Classify actual business writes versus read/probe/presign semantics; existing middleware intent may still be attempted after response. Add exact transaction/fault/recovery evidence for reachable business mutations.'
    boundary = route.get('direct_boundary') or {}
    file = args.repo / boundary.get('file', '')
    if file.is_file():
        route['direct_source_sha256'] = hashlib.sha256(file.read_bytes()).hexdigest()
    counts[route['reviewed_disposition']] += 1
report.update({
    'version': 3,
    'unused_evidence': sorted(reviewed.keys() - {route['handler'] for route in report['routes']}),
    'source_backend_head': subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=args.repo, text=True).strip(),
    'source_tracked_dirty_files': subprocess.check_output(['git', 'diff', '--no-renames', '--name-only', '-z', 'HEAD', '--'],
                                                    cwd=args.repo).decode('utf8').split('\0')[:-1],
    'counts_by_reviewed_disposition': dict(counts),
    'acceptance_limit': 'This is a route boundary review aid with evidence scopes, not a PASS/FAIL count, not262 defects, and not61 defect or full release completion. Shared-call reachability is never evidence of a particular successful branch.'
})
args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2) + '\n')
print(json.dumps(dict(route_count=report['route_count'], dispositions=dict(counts)), ensure_ascii=False))
