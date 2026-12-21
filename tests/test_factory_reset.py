import fcntl
import importlib.machinery
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import json

ROOT = Path(__file__).resolve().parents[1]
loader = importlib.machinery.SourceFileLoader('factory_reset', str(ROOT / 'overlay-debian/usr/lib/aico/aico-factory-reset'))
spec = importlib.util.spec_from_loader(loader.name, loader)
reset = importlib.util.module_from_spec(spec)
loader.exec_module(reset)


class FactoryResetTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.data = self.root / 'userdata'
        self.sd = self.root / 'sd'
        self.sd.mkdir()
        self.write('system/machine-id', 'factory-identity')
        self.write('agent/memory/private', 'conversation')
        self.write('system/env', 'USER_SECRET=secret')
        self.write('aico/speaker_profiles/user.json', 'voiceprint')
        self.write('system/usb-internet.json', 'old-preferences')
        self.write('system/device-password', 'old-password')
        self.write('system/tailscale/tailscaled.state', 'private-node-key')
        self.write('system/tailscale/enabled', '1')
        self.write('debian/wifi/wpa_supplicant-wlan0.conf', 'old-network')
        self.write('debian/ota/config.json', json.dumps({'factory_version': 'v1', 'github_token': 'secret', 'github_proxy_url': 'old'}))
        self.write('ota/state.json', json.dumps({'current_version': 'v2', 'data_snapshot_path': 'old'}))
        self.write('ota/transactions/old/userdata/system/env', 'backup-secret')
        (self.sd / 'aico/audio').mkdir(parents=True)
        (self.sd / 'aico/audio/recording').write_text('private')
        (self.sd / 'photos').mkdir()
        (self.sd / 'photos/picture').write_text('keep')

    def write(self, name, text):
        path = self.data / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def test_erases_user_data_and_old_backups_but_keeps_identity_and_sd_files(self):
        reset.clean(self.data, self.sd)
        self.assertFalse((self.data / 'agent/memory').exists())
        self.assertFalse((self.data / 'system/env').exists())
        self.assertFalse((self.data / 'aico/speaker_profiles').exists())
        self.assertFalse((self.data / 'system/usb-internet.json').exists())
        self.assertFalse((self.data / 'system/device-password').exists())
        self.assertFalse((self.data / 'system/tailscale').exists())
        self.assertFalse((self.data / 'ota/transactions').exists())
        self.assertFalse((self.sd / 'aico').exists())
        self.assertEqual((self.sd / 'photos/picture').read_text(), 'keep')
        self.assertEqual((self.data / 'system/machine-id').read_text(), 'factory-identity')
        self.assertEqual(json.loads((self.data / 'debian/ota/config.json').read_text()), {'factory_version': 'v1'})
        self.assertEqual(json.loads((self.data / 'ota/state.json').read_text()), {'current_version': 'v2'})
        self.assertNotIn('old-network', (self.data / 'debian/wifi/wpa_supplicant-wlan0.conf').read_text())
        reset.clean(self.data, self.sd)  # Repeat after an interrupted attempt.
        self.assertEqual((self.sd / 'photos/picture').read_text(), 'keep')

    def test_cleans_legacy_artifacts_and_custom_files_without_removing_shared_files(self):
        for path in ('ota/config.json', 'ota/config_web_ota_update.log', 'swapfile', 'home/aico/.old'):
            self.write(path, 'previous user data')
        self.write('custom/audio/keep.wav', 'unrelated recording')
        self.write('custom/audio/msg_100_deadbeef.wav', 'RIFF1234WAVE')
        self.write('custom/audio/msg_100_cafebabe.wav', 'unverified recording')
        self.write('custom/speaker/owner.json', '{"id":"owner","created_at":"2026-01-01T00:00:00Z"}')
        (self.data / 'custom/speaker/owner.f32').write_bytes(bytes(2048))
        self.write('custom/speaker/other.json', '{"id":"other"}')
        self.write('debian/ota/config.json', json.dumps({
            'factory_version': 'v1', 'github_token_path': str(self.data / 'custom/keep.txt'),
        }))
        self.write('custom/keep.txt', 'unknown ownership')
        warnings = []
        reset.clean(self.data, configured={
            'audio': str(self.data / 'custom/audio'), 'speaker': str(self.data / 'custom/speaker'),
        }, record_warnings=warnings.append)

        for path in ('ota/config.json', 'ota/config_web_ota_update.log', 'swapfile', 'home/aico/.old',
                     'custom/audio/msg_100_deadbeef.wav', 'custom/speaker/owner.json', 'custom/speaker/owner.f32'):
            self.assertFalse((self.data / path).exists(), path)
        for path in ('custom/audio/keep.wav', 'custom/audio/msg_100_cafebabe.wav',
                     'custom/speaker/other.json', 'custom/keep.txt'):
            self.assertTrue((self.data / path).exists(), path)
        self.assertTrue((self.data / 'home/aico').is_dir())
        self.assertEqual(warnings, [{'custom_data', 'custom_ota_token'}])

    def test_boot_reset_with_corrupt_config_reuses_generation_after_failure(self):
        self.write('system/factory-reset.pending', '1\n')
        self.write('agent/agent.toml', '[unclosed')
        self.write('agent/routines/state.json', '{"owns_timer": false}')
        sys_block = self.root / 'sys-block'
        sys_block.mkdir()
        with patch.object(reset.subprocess, 'run', side_effect=OSError('interrupted')):
            with self.assertRaises(OSError):
                reset.reset_at_boot(self.data, sys_block, None)
        plan = json.loads((self.data / 'system/factory-reset-sd').read_text())
        self.assertTrue((self.data / 'system/factory-reset.pending').exists())
        self.assertFalse((self.data / 'system/factory-reset-completed').exists())

        card = sys_block / 'mmcblk9/device'
        card.mkdir(parents=True)
        (card / 'type').write_text('SD\n')
        (card / 'cid').write_text('inserted-after-reset-started\n')
        with patch.object(reset.subprocess, 'run') as run:
            with self.assertRaisesRegex(RuntimeError, 'remove the current SD card'):
                reset.reset_at_boot(self.data, sys_block, None)
            run.assert_not_called()
            (card / 'type').unlink()
            reset.reset_at_boot(self.data, sys_block, None)
        completion = json.loads((self.data / 'system/factory-reset-completed').read_text())
        self.assertEqual(completion['generation'], plan['generation'])
        self.assertIn('agent_config_unreadable', completion['warnings'])
        routines = json.loads((self.data / 'agent/routines/state.json').read_text())
        self.assertTrue(routines['owns_timer'])
        self.assertEqual(routines['routines'], [])
        self.assertFalse((self.data / 'system/factory-reset.pending').exists())

    def test_boot_reset_rejects_replacement_card_but_retries_without_card(self):
        self.write('system/factory-reset.pending', '1\n')
        sys_block = self.root / 'sys-block'
        card = sys_block / 'mmcblk9/device'
        card.mkdir(parents=True)
        card_type = card / 'type'
        card_type.write_text('SD\n')
        cid = card / 'cid'
        cid.write_text('original\n')

        # Fail the first attempt after it records the card, without mounting.
        with patch.object(Path, 'mkdir', side_effect=OSError('card unavailable')):
            with self.assertRaisesRegex(OSError, 'card unavailable'):
                reset.reset_at_boot(self.data, sys_block, None)
        plan = json.loads((self.data / 'system/factory-reset-sd').read_text())

        cid.write_text('replacement\n')
        with patch.object(reset.subprocess, 'run') as run:
            with self.assertRaisesRegex(RuntimeError, 'remove the current SD card'):
                reset.reset_at_boot(self.data, sys_block, None)
            run.assert_not_called()
            self.assertTrue((self.data / 'system/factory-reset.pending').exists())
            self.assertTrue((self.data / 'agent/memory/private').exists())

            card_type.unlink()
            reset.reset_at_boot(self.data, sys_block, None)
            run.assert_called_once()
        self.assertFalse((self.data / 'system/factory-reset.pending').exists())
        self.assertFalse((self.data / 'agent/memory/private').exists())
        completion = json.loads((self.data / 'system/factory-reset-completed').read_text())
        self.assertEqual(completion['generation'], plan['generation'])

    def test_managed_symlink_does_not_delete_external_content(self):
        import shutil
        shutil.rmtree(self.sd / 'aico')
        (self.sd / 'aico').symlink_to(self.sd / 'photos', target_is_directory=True)
        reset.clean(self.data, self.sd)
        self.assertEqual((self.sd / 'photos/picture').read_text(), 'keep')

    def test_symlink_ancestor_rejected_before_user_data_is_deleted(self):
        import shutil
        shutil.rmtree(self.data / 'debian')
        (self.data / 'debian').symlink_to(self.sd, target_is_directory=True)
        with self.assertRaises(RuntimeError):
            reset.clean(self.data, self.sd)
        self.assertTrue((self.data / 'agent/memory/private').exists())

    def test_atomic_ota_rewrite_ignores_preexisting_temporary_symlink(self):
        outside = self.root / 'outside'
        outside.write_text('keep')
        (self.data / 'debian/ota/config.reset-tmp').symlink_to(outside)
        reset.clean(self.data, self.sd)
        self.assertEqual(outside.read_text(), 'keep')

    def test_atomic_write_does_not_follow_destination_symlink(self):
        outside = self.root / 'outside'
        outside.write_text('keep')
        target = self.data / 'system/factory-reset-sd'
        target.symlink_to(outside)
        reset.atomic_write(target, 'new state')
        self.assertEqual(outside.read_text(), 'keep')
        self.assertFalse(target.is_symlink())
        self.assertEqual(target.read_text(), 'new state')

    def test_retry_after_partial_cleanup_preserves_unmanaged_data(self):
        original = reset.remove
        def interrupted(path):
            if path == self.data / 'system/env':
                raise OSError('simulated power interruption')
            original(path)
        with patch.object(reset, 'remove', side_effect=interrupted):
            with self.assertRaises(OSError):
                reset.clean(self.data, self.sd)
        self.assertFalse((self.data / 'agent').exists())
        reset.clean(self.data, self.sd)
        self.assertEqual((self.data / 'system/machine-id').read_text(), 'factory-identity')
        self.assertEqual((self.sd / 'photos/picture').read_text(), 'keep')
        self.assertFalse((self.data / 'system/env').exists())

    def test_pending_or_invalid_ota_state_preserves_all_data_for_recovery(self):
        self.write('system/factory-reset.pending', '1\n')
        for phase in ('writing', 'pending-reboot', 'rollback-requested', 'unknown', None):
            with self.subTest(phase=phase):
                original = json.dumps({'phase': phase, 'data_snapshot_path': 'old'})
                self.write('ota/state.json', original)
                with self.assertRaises(RuntimeError):
                    reset.clean(self.data, self.sd)
                self.assertEqual((self.data / 'ota/state.json').read_text(), original)
                self.assertEqual((self.data / 'ota/transactions/old/userdata/system/env').read_text(), 'backup-secret')
                self.assertEqual((self.data / 'agent/memory/private').read_text(), 'conversation')
                self.assertEqual((self.sd / 'aico/audio/recording').read_text(), 'private')
                self.assertTrue((self.data / 'system/factory-reset.pending').exists())
        self.write('ota/state.json', '{invalid')
        with self.assertRaises(ValueError):
            reset.clean(self.data, self.sd)
        self.assertEqual((self.data / 'agent/memory/private').read_text(), 'conversation')
        self.assertIn('github_token', json.loads((self.data / 'debian/ota/config.json').read_text()))

    def test_cleanup_uses_configured_updater_lock_and_holds_it_through_deletion(self):
        for customized in (False, True):
            with self.subTest(customized=customized):
                lock_path = self.data / ('ota/custom/update.lock' if customized else 'ota/update.lock')
                state_dir = self.data / ('ota/custom' if customized else 'ota')
                config = {'state_dir': str(state_dir), 'update_lock_path': str(lock_path)} if customized else {}
                self.write('debian/ota/config.json', json.dumps(config))
                state_path = state_dir / 'state.json'
                state_path.parent.mkdir(parents=True, exist_ok=True)
                state_path.write_text(json.dumps({'phase': 'committed', 'data_snapshot_path': 'old'}))
                snapshot = state_dir / 'transactions/old/data'
                snapshot.parent.mkdir(parents=True, exist_ok=True)
                snapshot.write_text('rollback data')
                with lock_path.open('a') as updater:
                    fcntl.flock(updater, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    with self.assertRaisesRegex(RuntimeError, 'OTA update is running'):
                        reset.clean(self.data, self.sd)
                    self.assertEqual(json.loads(state_path.read_text())['data_snapshot_path'], 'old')
                    self.assertTrue(snapshot.exists())
                    self.assertTrue((self.data / 'agent/memory/private').exists())
                original = reset.remove
                def check_locked(path):
                    with lock_path.open('a') as contender:
                        with self.assertRaises(BlockingIOError):
                            fcntl.flock(contender, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    original(path)
                with patch.object(reset, 'remove', side_effect=check_locked):
                    reset.clean(self.data, self.sd)
                self.assertNotIn('data_snapshot_path', json.loads(state_path.read_text()))
                self.assertFalse(snapshot.exists())
                with lock_path.open('a') as updater:
                    fcntl.flock(updater, fcntl.LOCK_EX | fcntl.LOCK_NB)
                self.write('agent/memory/private', 'conversation')


if __name__ == '__main__':
    unittest.main()
