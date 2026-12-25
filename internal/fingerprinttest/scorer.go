package fingerprinttest

const ScorerScript = `#!/usr/bin/python3 -I
import json, os, pathlib, resource, signal, sys, time

gated = sys.argv[0] == '-c'
if gated:
    program = pathlib.Path(os.environ['RELAYGAUGE_FINGERPRINT_PACKAGE_DIR'])
    mode = program.with_suffix('.fault').read_text()
else:
    program = pathlib.Path(sys.argv[0])
    mode = program.name
assert 'SYNTHETIC_PARENT_ONLY' not in os.environ
if sys.argv[1:] == ['fingerprint-verify']:
    program.with_suffix('.pid').write_text(str(os.getpid()))
    if mode == 'hang':
        time.sleep(10)
    print(os.environ['RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST'] if mode == 'healthy' else 'fixture-invalid', end='')
    sys.exit(0)
assert sys.argv[1:] == ['fingerprint-score']
request = json.load(sys.stdin)
assert request['package_id'] == os.environ['RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST']
answer = request['outputs'][0]['text']
print('fixture-stderr', answer, file=sys.stderr)
program.with_suffix('.pid').write_text(str(os.getpid()))
if gated:
    while not program.with_suffix('.release').exists():
        time.sleep(0.01)
prefix = 'synthetic' if gated else 'model'
response = dict(protocol_version=1, package_id=request['package_id'], status='scored',
    valid_answer_count=3, probability_status='unavailable',
    diagnostics=[dict(index=index, accepted=True, parsed_numbers=count, minimum_numbers=minimum)
        for index, (count, minimum) in enumerate([(296,163),(311,172),(327,180)])],
    candidates=[dict(model='%s-%02d' % (prefix, index), score=89-index) for index in range(89)])
payload = json.dumps(response).ljust(256 * 1024)
if mode == 'overflow':
    sys.stdout.write(payload + ' ')
    sys.stdout.flush()
    time.sleep(10)
elif mode == 'healthy':
    sys.stdout.write(payload)
elif mode == 'echo':
    print(json.dumps(dict(protocol_version=1, package_id=request['package_id'], status='failed', error_code=answer)))
elif mode == 'hang':
    time.sleep(10)
elif mode == 'crash':
    os.kill(os.getpid(), signal.SIGKILL)
elif mode == 'nonzero':
    sys.stdout.write(payload)
    sys.exit(73)
elif mode == 'broken':
    print('fixture-stdout', answer)
elif mode == 'memory':
    budget = 64 * 1024 * 1024
    resource.setrlimit(resource.RLIMIT_AS, (budget, budget))
    assert resource.getrlimit(resource.RLIMIT_AS) == (budget, budget)
    held = bytearray(16 * 1024 * 1024)
    try:
        bytearray(80 * 1024 * 1024)
    except MemoryError:
        peak = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
        program.with_suffix('.peak').write_text(str(peak))
        sys.exit(74)
    sys.stdout.write(payload)
elif mode == 'wrong-package':
    response['package_id'] = '0' * 64
    print(json.dumps(response))
elif mode == 'missing':
    response['candidates'].pop()
    print(json.dumps(response))
elif mode == 'duplicate':
    response['candidates'][-1] = response['candidates'][-2]
    print(json.dumps(response))
else:
    sys.exit(2)
`
