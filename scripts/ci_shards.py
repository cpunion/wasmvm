#!/usr/bin/env python3
"""Check that LLGo shards run every repository test package exactly once."""
import argparse
from collections import Counter
import json
from pathlib import Path
import re

ROOT = Path(__file__).resolve().parents[1]
INPUTS = {'core2', 'core3', 'core_extensions', 'preview1', 'wasi_threads', 'component'}
MODULES = {'benchmarks/p3io'}
PACKAGE_INPUTS = {
    './internal/compiler/codegen': {'core2'},
    './internal/compiler/opt': {'core2'},
}


def validate(shards, root=ROOT):
    expected = {
        './' + str(path.parent.relative_to(root))
        for directory in ('internal', 'pkg', 'cmd')
        for path in (root / directory).rglob('*_test.go')
        if 'testdata' not in path.relative_to(root).parts
    }
    packages, modules = [], []
    names = set()
    for shard in shards:
        name = shard['name']
        if not re.fullmatch('[a-z][a-z0-9]*', name) or name in names:
            raise ValueError('invalid or duplicate shard name')
        names.add(name)
        paths = shard['packages'].split()
        directory = shard.get('directory', '.')
        if not set(shard['inputs'].split()) <= INPUTS:
            raise ValueError('invalid shard input/CLI configuration')
        if directory != '.':
            if directory not in MODULES or paths != ['./...'] or shard['inputs']:
                raise ValueError('invalid auxiliary module configuration')
            modules.append(directory)
            continue
        if not paths or any(not re.fullmatch(r'\./(?:internal|pkg|cmd)/[a-z0-9_/-]+', p) for p in paths):
            raise ValueError('invalid package list')
        for path in paths:
            missing = PACKAGE_INPUTS.get(path, set()) - set(shard['inputs'].split())
            if missing:
                raise ValueError(f'missing required inputs for {path}: {sorted(missing)}')
        packages.extend(paths)
    if Counter(modules) != Counter(MODULES):
        raise ValueError('auxiliary module coverage mismatch')
    duplicate = [p for p, count in Counter(packages).items() if count != 1]
    if duplicate or set(packages) != expected:
        raise ValueError(f'package coverage mismatch: duplicates={duplicate}, '
                         f'missing={sorted(expected - set(packages))}, '
                         f'extra={sorted(set(packages) - expected)}')
    return len(packages)



def validate_matrix(shards, workflow=None):
    # The owned workflow uses a JSON list so this check needs no YAML dependency.
    if workflow is None:
        workflow = (ROOT / '.github/workflows/llgo-platform.yml').read_text()
    lists = re.findall(r'^        shard: (\[[^\n]+\])$', workflow, re.MULTILINE)
    if len(lists) != 1:
        raise ValueError('expected one explicit semantic shard matrix')
    names = json.loads(lists[0])
    if Counter(names) != Counter(shard['name'] for shard in shards):
        raise ValueError('workflow shard matrix differs from the complete plan')


def validate_platforms(workflow=None):
    if workflow is None:
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
    match = re.search(r'^  llgo:\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)', workflow, re.MULTILINE | re.DOTALL)
    if match is None:
        raise ValueError('missing per-platform LLGo workflow')
    job = match[1]
    if 'needs:' in job or 'uses: ./.github/workflows/llgo-platform.yml' not in job:
        raise ValueError('LLGo platforms must have independent warmup dependencies')
    platforms = re.findall(r'\{name: ([a-z0-9-]+), runner: ([a-z0-9.-]+)\}', job)
    if Counter(platforms) != Counter([('linux-amd64', 'ubuntu-24.04'), ('macos-arm64', 'macos-15')]):
        raise ValueError('LLGo platform coverage differs from the complete plan')
    for name, variable in [('go-version', 'GO_VERSION'), ('llgo-revision', 'LLGO_REVISION')]:
        selected = re.search(r'^      ' + name + r": ['\"]?([a-zA-Z0-9.-]+)['\"]?\s*$", job, re.MULTILINE)
        pinned = re.search(r'^  ' + variable + r": ['\"]?([a-zA-Z0-9.-]+)['\"]?\s*$", workflow, re.MULTILINE)
        if not selected or not pinned or selected[1] != pinned[1]:
            raise ValueError('reusable LLGo workflow differs from pinned toolchain')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--github-output', type=Path)
    parser.add_argument('--shard', help='select one independently scheduled semantic job')
    args = parser.parse_args()
    shards = json.loads((ROOT / '.github/llgo-shards.json').read_text())
    count = validate(shards)
    validate_matrix(shards)
    validate_platforms()
    selected = next((s for s in shards if s['name'] == args.shard), None)
    if args.shard and selected is None:
        parser.error('unknown semantic shard: ' + args.shard)
    if args.github_output:
        with args.github_output.open('a') as output:
            if selected is None:
                output.write('shards=' + json.dumps(shards, separators=(',', ':')) + '\n')
            else:
                output.write('packages=' + selected['packages'] + '\n')
                output.write('inputs=' + selected['inputs'] + '\n')
                directory = selected.get('directory', '.')
                output.write('directory=' + directory + '\n')
                output.write('timeout=' + ('8m' if directory == '.' else '2m') + '\n')
    print(f'Validated {count} root test packages and {len(MODULES)} auxiliary module, once each across {len(shards)} LLGo shards')


if __name__ == '__main__':
    main()
