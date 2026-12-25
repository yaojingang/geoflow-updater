"""Regressions for native maintenance acceptance under protocol 5."""
import importlib.util
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location('planned_host', Path(__file__).with_name('planned-host-rehearsal.py'))
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)
docker_spec = importlib.util.spec_from_file_location(
    'planned_docker', Path(__file__).with_name('planned-rehearsal-docker.py'))
docker = importlib.util.module_from_spec(docker_spec)
docker_spec.loader.exec_module(docker)


class ReachedSignedBaseline(Exception):
    pass


class ReachedExplicitRestore(Exception):
    pass


class PlannedRecoveryAcceptanceTests(unittest.TestCase):
    def rehearsal(self, scenario='upgrade'):
        rehearsal = host.Rehearsal.__new__(host.Rehearsal)
        rehearsal.args = SimpleNamespace(scenario=scenario)
        rehearsal.candidate = Path('/candidate')
        rehearsal.manifest = {'release_sequence': host.LEGACY_BASELINE['release_sequence'] + 1}
        return rehearsal

    def test_pg_restore_audit_records_blocked_and_permitted_attempts(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            authority = state / 'recovery-control/primary/authority.json'
            authority.parent.mkdir(parents=True)
            authority.write_text(json.dumps({'state': {'transaction_id': 'rollback-id', 'epoch': 'generation'},
                                             'point_id': 'update-checkpoint'}))
            fault = state / 'planned-rehearsal-block-restore'
            fault.touch()
            arguments = ['docker', 'compose', 'exec', '-T', 'postgres', 'sh', '-c', 'exec pg_restore --exit-on-error']
            with (patch.object(docker, 'STATE', state),
                  patch.object(docker, 'FAULT', state / 'unarmed'),
                  patch.object(docker.sys, 'argv', arguments),
                  patch.object(docker.os, 'execv') as execute):
                self.assertEqual(docker.main(), 98)
                execute.assert_not_called()
                fault.unlink()
                docker.main()
                execute.assert_called_once_with('/usr/bin/docker', ['/usr/bin/docker', *arguments[1:]])
            audit = [json.loads(line) for line in (state / 'planned-rehearsal-restore-attempts.jsonl').read_text().splitlines()]
            self.assertEqual(audit, [{'transaction_id': 'rollback-id', 'epoch': 'generation',
                                      'point_id': 'update-checkpoint', 'blocked': blocked}
                                     for blocked in (True, False)])

    def test_restart_compares_operation_content_and_rejects_a_restore_replay(self):
        original = {'id': 'explicit-restore', 'status': 'succeeded', 'stages': [{'name': 'verify', 'status': 'succeeded'}]}
        serialized = json.loads(json.dumps(original, separators=(',', ':'), sort_keys=True))
        for outcome, second, attempts in [
            ('same', serialized, [[], []]),
            ('changed', {**serialized, 'id': 'different-restore'}, [[], []]),
            ('replayed', serialized, [[], [{'transaction_id': original['id']}]]),
        ]:
            with self.subTest(outcome=outcome):
                rehearsal = self.rehearsal()
                rehearsal.api = Mock(side_effect=[original, second])
                rehearsal.recovery_state = Mock(return_value={'phase': 'http_ready', 'epoch': 'restored'})
                rehearsal.restore_attempts = Mock(side_effect=attempts)
                rehearsal.run = Mock()
                rehearsal.wait_for_agent = Mock()
                rehearsal.assert_background_held = Mock()
                rehearsal.record = Mock()
                if outcome == 'same':
                    rehearsal.verify_after_restart()
                    rehearsal.assert_background_held.assert_called_once()
                else:
                    with self.assertRaisesRegex(RuntimeError, 'repeated or changed generation'):
                        rehearsal.verify_after_restart()

    def test_published_release_is_the_upgrade_baseline(self):
        published = host.read_json(host.target(host.REPO / 'tuf/repository', 'releases/current.json'))
        self.assertEqual(host.LEGACY_BASELINE, {key: published[key] for key in host.LEGACY_BASELINE})

    def test_official_signed_baseline_reaches_runtime(self):
        rehearsal = self.rehearsal()
        rehearsal.repository = Mock(side_effect=ReachedSignedBaseline)
        baseline = dict(host.LEGACY_BASELINE)
        with tempfile.TemporaryDirectory() as directory:
            manifest = Path(directory) / 'current.json'
            manifest.write_text(json.dumps(baseline))
            with patch.object(host, 'target', return_value=manifest):
                with self.assertRaises(ReachedSignedBaseline):
                    rehearsal.legacy()
                manifest.write_text(json.dumps({**baseline, 'source_commit': 'f' * 40}))
                with self.assertRaisesRegex(RuntimeError, 'official signed Core baseline'):
                    rehearsal.legacy()
        rehearsal.repository.assert_called_once()

    def test_a_crash_scenario_uses_one_clean_baseline_and_stops_after_restoration(self):
        for scenario, expected in [('crash-upgrade', ('upgrade', False)),
                                   ('crash-recovery-backoff', ('upgrade', True))]:
            with self.subTest(scenario=scenario):
                rehearsal = self.rehearsal(scenario)
                rehearsal.legacy = Mock()
                rehearsal.repository = Mock()
                rehearsal.crash = Mock()
                rehearsal.fixture = Mock(side_effect=AssertionError('Restored VM must not start another upgrade'))
                rehearsal.upgrade()
                rehearsal.legacy.assert_called_once_with()
                rehearsal.repository.assert_called_once_with(Path('/candidate/tuf/repository'))
                self.assertEqual(len(rehearsal.crash.call_args_list), 1)
                arguments, keywords = rehearsal.crash.call_args
                self.assertEqual((arguments[0], keywords.get('block_restore', False)), expected)
                rehearsal.fixture.assert_not_called()

    def test_interrupted_upgrade_verifies_the_original_hold_before_authorizing_the_exact_point(self):
        for stage, checkpoint in [('backup', None), ('upgrade', 'update-point')]:
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as directory:
                rehearsal = self.rehearsal('crash-' + stage)
                rehearsal.manifest['version'] = '3.2.1'
                state = Path(directory)
                marker = state / 'marker'
                (state / 'release-transaction.json').write_text(json.dumps({
                    'operation_id': 'update-id', 'stage': stage, 'traffic_opened': False,
                    'recovery_point_id': checkpoint, 'status': 'recovery_required',
                }))
                source_recovery = {'phase': 'ready', 'epoch': 'source-epoch'}
                (state / 'authority.json').write_text(json.dumps({'state': source_recovery}))
                held = {'id': 'update-id', 'kind': 'update', 'status': 'recovery_required',
                        'recovery_point_id': checkpoint, 'completed_at': 'now'}
                events = []
                rehearsal.source_recovery_state = source_recovery
                rehearsal.fixture = Mock(side_effect=lambda **_: events.append('fixture'))
                rehearsal.preview = Mock(return_value={'allow_maintenance': True})
                rehearsal.mutate = Mock(side_effect=lambda *args, **kwargs: (
                    events.append('manual-backup') or {'kind': 'backup', 'recovery_point_id': 'manual-point'}))
                rehearsal.verify_legacy_point = Mock(side_effect=lambda point, reason: events.append((point, reason)))
                rehearsal.corrupt = Mock(side_effect=lambda *_: events.append('change-fixture'))
                rehearsal.assert_fixture_values = Mock()
                rehearsal.recovery_state = Mock(return_value=source_recovery)
                rehearsal.run = Mock()
                rehearsal.save = Mock()
                rehearsal.record = Mock()
                rehearsal.restore_attempts = Mock(return_value=[])
                rehearsal.wait = Mock(side_effect=lambda predicate, *_: predicate())

                def request(method, endpoint, *_, expected=200, **kwargs):
                    if (method, endpoint, expected) == ('POST', 'updates', 202):
                        marker.touch()
                        events.append('start-upgrade')
                        return {'id': held['id']}
                    if method == 'POST' and expected == 409:
                        events.append('block-' + endpoint)
                        return {'error': 'operation_active'}
                    if (method, endpoint) == ('GET', 'operations/current'):
                        return held
                    self.fail(f'Unexpected request {method} {endpoint} {expected}')

                def operation(identity, statuses, _label):
                    self.assertEqual((identity, statuses), ('update-id', ['recovery_required']))
                    events.append('held')
                    return held

                rehearsal.api = Mock(side_effect=request)
                rehearsal.operation = Mock(side_effect=operation)
                rehearsal.explicit_rollback = Mock(side_effect=ReachedExplicitRestore)
                with (patch.multiple(host, INSTANCE=state, CONTROL=state, MARKER=marker, FAULT=state / 'fault'),
                      self.assertRaises(ReachedExplicitRestore)):
                    rehearsal.crash(stage)
                point = checkpoint or 'manual-point'
                if checkpoint:
                    self.assertNotIn('manual-backup', events)
                    self.assertIn((point, 'update-to-3.2.1'), events)
                    self.assertLess(events.index('start-upgrade'), events.index('change-fixture'))
                else:
                    self.assertEqual(events[:5], ['fixture', 'manual-backup', (point, 'manual-backup'),
                                                  'change-fixture', 'start-upgrade'])
                self.assertLess(events.index('held'), events.index('block-backups'))
                self.assertIn('block-updates', events)
                rehearsal.explicit_rollback.assert_called_once_with(point, 'recover-' + stage, manual=not checkpoint)

    def test_manual_restore_uses_the_installed_host_cli_and_update_checkpoint_uses_scoped_authorization(self):
        rehearsal = self.rehearsal()
        result = {'id': 'restore-id', 'kind': 'rollback', 'status': 'succeeded'}
        rehearsal.run = Mock(return_value=json.dumps(result))
        rehearsal.mutate = Mock(return_value=result)
        rehearsal.save = Mock()
        self.assertEqual(rehearsal.explicit_rollback('manual-point', 'manual', manual=True), result)
        rehearsal.run.assert_called_once_with('geoflow-updater', 'rollback', '--instance', 'primary',
                                              '--recovery-point', 'manual-point', '--json')
        rehearsal.mutate.assert_not_called()
        self.assertEqual(rehearsal.explicit_rollback('update-point', 'checkpoint', manual=False), result)
        rehearsal.mutate.assert_called_once_with('rollbacks', 'rollback', {'recovery_point_id': 'update-point'}, 'checkpoint')

    def test_manual_point_checks_every_component_before_use(self):
        rehearsal = self.rehearsal()
        rehearsal.save = Mock()
        point = '20261110T120000Z-1234abcd'
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'site'
            state = Path(directory) / 'state'
            backups = Path(directory) / 'backups'
            backup = backups / point
            (backup / 'managed').mkdir(parents=True)
            files = {}
            paths = {'site.env': root / '.env.prod', 'version.json': root / 'version.json',
                     'managed/instance.yml': state / 'instance.yml', 'managed/release.env': state / 'release.env',
                     'managed/docker-compose.yml': state / 'docker-compose.managed.yml'}
            for name in set(paths) | {'database.dump', 'redis.tar.gz', 'storage.tar.gz'}:
                path = backup / name
                path.write_text(name)
                files[name] = {'size': len(name), 'sha256': host.sha(path)}
            rehearsal.baseline_hashes = {str(path): files[name]['sha256'] for name, path in paths.items()}
            (backup / 'manifest.json').write_text(json.dumps({'schema_version': 1, 'id': point, 'instance_id': 'primary',
                'root': str(root), 'reason': 'manual-backup',
                'release_sequence': host.LEGACY_BASELINE['release_sequence'], 'version': host.LEGACY_BASELINE['version'],
                'deployment': {}, 'files': files}))
            with patch.multiple(host, ROOT=root, INSTANCE=state, BACKUPS=backups):
                rehearsal.verify_legacy_point(point, 'manual-backup')
                (backup / 'database.dump').write_text('Database.dump')
                with self.assertRaisesRegex(RuntimeError, 'component checksum or length differs: database.dump'):
                    rehearsal.verify_legacy_point(point, 'manual-backup')

    def test_backoff_observes_reconciliation_after_restart_without_a_second_pg_restore(self):
        for replay in [False, True]:
            with self.subTest(replay=replay), tempfile.TemporaryDirectory() as directory:
                rehearsal = self.rehearsal('crash-recovery-backoff')
                fault = Path(directory) / 'restore-fault'
                failed = {'id': 'failed-rollback-id', 'kind': 'rollback', 'recovery_point_id': 'update-point',
                          'status': 'recovery_required', 'completed_at': 'time'}
                pending = {**failed, 'reconcile_attempts': 1, 'next_reconcile_at': '2026-11-10T12:00:30Z'}
                restarted = {**failed, 'reconcile_attempts': 2, 'next_reconcile_at': '2026-11-10T12:01:30Z'}
                repeated = {**failed, 'reconcile_attempts': 3, 'next_reconcile_at': '2026-11-10T12:03:30Z'}
                attempt = {'transaction_id': failed['id'], 'epoch': 'new-epoch',
                           'point_id': failed['recovery_point_id'], 'blocked': True}
                reconciliation = iter([pending, restarted, restarted, repeated])
                state = {'phase': 'restoring', 'transaction_id': failed['id'], 'epoch': 'new-epoch'}
                rehearsal.source_recovery_state = {'epoch': 'source-epoch'}
                rehearsal.recovery_state = Mock(return_value=state)
                rehearsal.restore_attempts = Mock(side_effect=[[attempt], [attempt] + ([{**attempt, 'blocked': False}] if replay else [])])
                rehearsal.operation = Mock(return_value=failed)
                rehearsal.wait = Mock(side_effect=lambda predicate, *_, **__: predicate() or predicate())
                rehearsal.wait_for_agent = Mock()
                rehearsal.save = Mock()
                rehearsal.record = Mock()
                rehearsal.assert_mutations_blocked = Mock()

                def request(method, endpoint, *args, expected=200):
                    if (method, endpoint, expected) == ('POST', 'rollbacks', 202):
                        self.assertTrue(fault.exists())
                        self.assertEqual(args, ({'recovery_point_id': 'update-point'}, 'rollback'))
                        return {'id': failed['id']}
                    self.assertEqual((method, endpoint), ('GET', 'operations/current'))
                    return next(reconciliation)

                def restart(*args):
                    self.assertEqual(args, ('systemctl', 'restart', 'geoflow-updater'))
                    self.assertFalse(fault.exists())

                rehearsal.api = Mock(side_effect=request)
                rehearsal.run = Mock(side_effect=restart)
                with patch.object(host, 'RESTORE_FAULT', fault):
                    if replay:
                        with self.assertRaisesRegex(RuntimeError, 'attempted PostgreSQL restoration'):
                            rehearsal.exercise_restore_backoff('update-point', 'update-id', {})
                        rehearsal.record.assert_not_called()
                    else:
                        self.assertEqual(rehearsal.exercise_restore_backoff('update-point', 'update-id', {}), failed)
                        self.assertEqual(rehearsal.record.call_args.args[0], 'rollback-backoff-held')
                rehearsal.operation.assert_called_once_with(failed['id'], ['recovery_required'], 'failed-explicit-rollback')
                self.assertFalse(fault.exists())

    def test_failing_docker_step_stops_once_without_waiting_for_the_fault_to_clear(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            (state / 'instances/primary').mkdir(parents=True)
            (state / 'instances/primary/release-transaction.json').write_text(json.dumps({'status': 'running', 'stage': 'upgrade'}))
            fault = state / 'fault'
            fault.write_text(json.dumps({'stage': 'upgrade', 'after': True, 'fail': True}))
            with (patch.multiple(docker, STATE=state, FAULT=fault, MARKER=state / 'marker'),
                  patch.object(docker.sys, 'argv', ['docker', 'compose', 'run', 'init']),
                  patch.object(docker.subprocess, 'run', return_value=SimpleNamespace(returncode=0)) as step,
                  patch.object(docker.time, 'sleep', side_effect=AssertionError('A failing step must not wait')),
                  patch.object(docker.os, 'execv') as execute):
                self.assertEqual(docker.main(), 97)
                execute.assert_not_called()
                docker.main()
                execute.assert_called_once()
                step.assert_called_once()

    def test_failed_upgrade_scenario_recovers_and_upgrades_again(self):
        rehearsal = self.rehearsal('failed-upgrade')
        rehearsal.legacy = Mock()
        rehearsal.repository = Mock()
        rehearsal.crash = Mock()
        rehearsal.failed_upgrade = Mock()
        rehearsal.fixture = Mock(side_effect=AssertionError('The scenario must own its fixture'))
        rehearsal.upgrade()
        rehearsal.failed_upgrade.assert_called_once_with()
        rehearsal.crash.assert_not_called()

    def reopened(self, directory, **changes):
        control = Path(directory)
        restored, following = 'b' * 32, 'c' * 32
        rehearsal = self.rehearsal()
        rehearsal.source_recovery_state = {'host_id': 'host', 'epoch': 'a' * 32}
        state = {'phase': 'ready', 'transaction_id': None, 'host_id': 'host', 'epoch': following, **changes.get('state', {})}
        record = {'reason': 'source_unchanged', 'transaction_id': 'restore-id', 'point_id': 'point', 'next_epoch': following, **changes.get('record', {})}
        (control / 'reopenings').mkdir()
        (control / 'reopenings' / (restored + '.json')).write_text(json.dumps(record))
        (control / 'authority.json').write_text(json.dumps({'state': state}))
        rehearsal.restore_attempts = Mock(return_value=[{'epoch': restored}])
        rehearsal.recovery_state = Mock(return_value=state)
        rehearsal.source_token = 'old-token'
        rehearsal.source_browser = object()
        for name in ['core_api', 'assert_session_rejected', 'assert_background_running', 'assert_writable', 'save']:
            setattr(rehearsal, name, Mock())
        return rehearsal

    def test_reopening_requires_a_new_generation_old_credentials_rejected_and_a_real_write(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(host, 'CONTROL', Path(directory)):
            rehearsal = self.reopened(directory)
            rehearsal.verify_reopened('label', 'source_unchanged', 'restore-id', 'point')
            rehearsal.core_api.assert_called_once_with('GET', 'tasks', token='old-token', expected=401)
            rehearsal.assert_session_rejected.assert_called_once()
            rehearsal.assert_background_running.assert_called_once_with('reopened-label')
            rehearsal.assert_writable.assert_called_once_with('label')
        for changes in [{'state': {'phase': 'http_ready'}}, {'state': {'epoch': 'a' * 32}, 'record': {'next_epoch': 'a' * 32}},
                        {'record': {'reason': 'confirmed'}}, {'record': {'transaction_id': 'other'}}, {'record': {'point_id': 'other'}}]:
            with (self.subTest(changes=changes), tempfile.TemporaryDirectory() as directory, patch.object(host, 'CONTROL', Path(directory)),
                  self.assertRaisesRegex(RuntimeError, 'did not commit one new generation')):
                self.reopened(directory, **changes).verify_reopened('label', 'source_unchanged', 'restore-id', 'point')

    def test_writable_site_refuses_the_old_generation_and_stores_one_record(self):
        for stale_code, stored, message in [('recovery_epoch_conflict', '1', None), ('other', '1', 'before the recovery could write'),
                                            ('recovery_epoch_conflict', '0', 'did not store a write')]:
            with self.subTest(code=stale_code, stored=stored):
                rehearsal = self.rehearsal()
                rehearsal.admin_password = 'generated'
                rehearsal.source_recovery_state = {'epoch': 'a' * 32}
                rehearsal.recovery_state = Mock(return_value={'epoch': 'c' * 32})
                for name in ['reset_browser', 'login']:
                    setattr(rehearsal, name, Mock())
                rehearsal.core_token = Mock(return_value='new-token')
                rehearsal.query = Mock(return_value=stored)
                rehearsal.core_api = Mock(side_effect=[{'error': {'code': stale_code}}, {'success': True}])
                if message:
                    with self.assertRaisesRegex(RuntimeError, message):
                        rehearsal.assert_writable('label')
                else:
                    rehearsal.assert_writable('label')
                    self.assertEqual([(call.kwargs['epoch'], call.kwargs['expected']) for call in rehearsal.core_api.call_args_list],
                                     [('a' * 32, 409), ('c' * 32, 201)])

    def test_running_background_requires_every_released_role(self):
        rehearsal = self.rehearsal()
        rehearsal.api = Mock(return_value={'background_status': 'ready', 'recovery': {'phase': 'ready'}})
        rehearsal.healthy = Mock()
        rehearsal.run = Mock(return_value='app\nweb\npostgres\nredis\nqueue\nscheduler\nreverb')
        rehearsal.assert_background_running('label')
        rehearsal.healthy.assert_called_once_with('label')
        rehearsal.run.return_value = 'app\nweb\npostgres\nredis\nqueue\nreverb'
        with self.assertRaisesRegex(RuntimeError, 'left services stopped'):
            rehearsal.assert_background_running('label')
        rehearsal.api.return_value = {'background_status': 'held', 'recovery': {'phase': 'http_ready'}}
        with self.assertRaisesRegex(RuntimeError, 'still reports a held recovery'):
            rehearsal.assert_background_running('label')

    def test_restoration_checks_held_boundary_instead_of_full_service_health(self):
        rehearsal = self.rehearsal()
        rehearsal.query = Mock(side_effect=['baseline', 'original migrations'])
        rehearsal.redis = Mock(return_value='baseline')
        rehearsal.baseline_hashes = {}
        rehearsal.migrations = 'original migrations'
        rehearsal.healthy = Mock(side_effect=AssertionError('Doctor requires intentionally held workers'))
        rehearsal.verify_recovery_hold = Mock()
        rehearsal.record = Mock()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            marker = root / 'storage/app/rehearsal.txt'
            marker.parent.mkdir(parents=True)
            marker.write_text('baseline')
            with patch.object(host, 'ROOT', root):
                rehearsal.restored('manual-rollback')
        rehearsal.verify_recovery_hold.assert_called_once_with('manual-rollback')
        rehearsal.healthy.assert_not_called()

    def test_held_boundary_requires_http_only_and_rejects_restarted_background_roles(self):
        rehearsal = self.rehearsal()
        state = {'epoch': 'a' * 32}
        caps = {'updater_protocol': 5, 'protocol_version': 2, 'background_status': 'held', 'actions': ['restore'],
                'recovery': {'phase': 'http_ready', 'epoch': state['epoch']}}
        rehearsal.api = Mock(return_value=caps)
        rehearsal.run = Mock(return_value='app\nweb\npostgres\nredis\nedge')
        rehearsal.public_health = Mock()
        rehearsal.assert_background_held(state)
        rehearsal.public_health.assert_called_once_with()
        rehearsal.api.assert_called_once_with('GET', 'capabilities', protocol=2)
        for role in ['queue', 'ai-optimization-queue', 'generation-queue', 'ai-quality-deadlines-queue', 'harness',
                     'scheduler', 'reverb']:
            with self.subTest(role=role):
                rehearsal.run.return_value = 'app\nweb\npostgres\nredis\n' + role
                with self.assertRaisesRegex(RuntimeError, 'reopened background services'):
                    rehearsal.assert_background_held(state)
        rehearsal.api.return_value = {**caps, 'actions': ['update', 'restore']}
        with self.assertRaisesRegex(RuntimeError, 'did not expose the held recovery boundary'):
            rehearsal.assert_background_held(state)

    def test_upgraded_site_runs_every_service_owns_its_storage_and_hides_internal_callbacks(self):
        def check(roles=host.BACKGROUND_ROLES, foreign='', code=404):
            rehearsal = self.rehearsal()
            rehearsal.container = Mock(return_value='app')
            rehearsal.run = Mock(side_effect=lambda *args, **_: '\n'.join(roles) if 'ps' in args else foreign)
            error = host.urllib.error.HTTPError('http://localhost', code, '', {}, None)
            with patch.object(host.urllib.request, 'urlopen', side_effect=error) as opened:
                rehearsal.verify_candidate_services()
            return [call.args[0] for call in opened.call_args_list]
        self.assertEqual([url.removeprefix(host.PUBLIC_URL) for url in check()],
                         ['/internal/ai-harness/sessions', '/index.php/internal/ai-harness/sessions'])
        for failure, message in [({'roles': host.BACKGROUND_ROLES - {'generation-queue'}}, 'generation-queue'),
                                 ({'foreign': 'storage/logs/laravel.log'}, 'does not own its storage'),
                                 ({'code': 401}, 'reachable through the public ingress')]:
            with self.subTest(message=message), self.assertRaisesRegex(RuntimeError, message):
                check(**failure)


if __name__ == '__main__':
    unittest.main()
