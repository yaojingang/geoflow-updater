#!/usr/bin/python3
"""Root-owned fault injection around the real Docker CLI on disposable test hosts."""
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import time

STATE = Path('/var/lib/geoflow-updater')
FAULT = STATE / 'planned-rehearsal-fault.json'
MARKER = STATE / 'planned-rehearsal-hit.json'


def matches(fault, transaction, arguments):
    if fault['stage'] == 'fresh-install':
        return 'geoflow:install' in arguments and 'artisan' in arguments
    if fault['stage'] == 'scheduler-freeze':
        return transaction.get('status') == 'running' and transaction.get('stage') == 'quiesce' and arguments[:2] == ['kill', '--signal=STOP']
    return transaction.get('status') == 'running' and transaction.get('stage') == fault['stage']


def record_restore_attempt():
    blocked = (STATE / 'planned-rehearsal-block-restore').exists()
    authority_path = STATE / 'recovery-control/primary/authority.json'
    authority = json.loads(authority_path.read_text()) if authority_path.exists() else {}
    state = authority.get('state', {})
    with (STATE / 'planned-rehearsal-restore-attempts.jsonl').open('a') as stream:
        stream.write(json.dumps({'transaction_id': state.get('transaction_id'), 'epoch': state.get('epoch'),
                                 'point_id': authority.get('point_id'), 'blocked': blocked}) + '\n')
    return blocked


def main():
    arguments = sys.argv[1:]
    restoring = any(shlex.split(argument)[:2] == ['exec', 'pg_restore'] for argument in arguments if argument.startswith('exec pg_restore '))
    if restoring and record_restore_attempt():
        print('planned rehearsal intentionally blocked PostgreSQL restore', file=sys.stderr)
        return 98
    fault = json.loads(FAULT.read_text()) if FAULT.exists() else None
    transaction_path = STATE / 'instances/primary/release-transaction.json'
    transaction = json.loads(transaction_path.read_text()) if transaction_path.exists() else {}
    if fault and matches(fault, transaction, arguments) and not MARKER.exists():
        if fault.get('after'):
            result = subprocess.run(['/usr/bin/docker', *arguments])
            if result.returncode:
                return result.returncode
        with MARKER.open('x') as marker:
            json.dump({'stage': fault['stage'], 'after': fault.get('after', False)}, marker)
        if fault.get('fail'):
            print('planned rehearsal intentionally failed ' + fault['stage'], file=sys.stderr)
            return 97
        while FAULT.exists():
            time.sleep(1)
        if fault.get('after'):
            return 0
    os.execv('/usr/bin/docker', ['/usr/bin/docker', *arguments])


if __name__ == '__main__':
    sys.exit(main())
