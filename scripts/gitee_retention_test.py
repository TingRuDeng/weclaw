import unittest
from unittest.mock import patch
import json
import subprocess
import gitee_retention as retention


def release(version, names=None):
    return {'id': version, 'tag_name': f'v0.1.{version}', 'attachments': [
        {'id': version * 10 + i, 'name': n, 'size': 10}
        for i, n in enumerate(names or sorted(retention.REQUIRED))]}


class RetentionTests(unittest.TestCase):
    def test_numeric_order_and_three_complete_versions(self):
        kept, deleted = retention.plan([release(i) for i in (8, 9, 10, 11)], 'v0.1.11')
        self.assertEqual(kept, {'v0.1.9', 'v0.1.10', 'v0.1.11'})
        self.assertEqual({r['tag_name'] for r, a in deleted}, {'v0.1.8'})

    def test_failed_upload_does_not_displace_available_versions(self):
        rows = [release(i) for i in (8, 9, 10)] + [release(11, ['checksums.txt'])]
        kept, deleted = retention.plan(rows, 'v0.1.11')
        self.assertEqual(len(kept), 4)
        self.assertEqual(deleted, [])

    def test_unknown_assets_and_prereleases_are_not_deleted(self):
        rows = [release(i) for i in (8, 9, 10, 11)]
        rows[0]['attachments'].append({'id': 99, 'name': 'notes.pdf', 'size': 10})
        rows.append(dict(release(7), tag_name='v0.1.7-rc1'))
        _, deleted = retention.plan(rows, 'v0.1.11')
        self.assertEqual({a['name'] for r, a in deleted}, retention.REQUIRED)

    def test_duplicate_assets_fail_closed(self):
        row = release(8)
        row['attachments'].append(row['attachments'][0])
        with self.assertRaises(ValueError):
            retention.plan([row], 'v0.1.8')


class BoundaryTests(unittest.TestCase):
    def test_pagination_reads_all_pages(self):
        api = retention.API('/unused')
        batch = [{'id': i} for i in range(1, 101)]
        with patch.object(api, 'request', side_effect=[batch, [{'id': 101}]]):
            self.assertEqual(len(api.listing('/releases')), 101)

    def test_repeated_page_fails_closed(self):
        api = retention.API('/unused')
        batch = [{'id': i} for i in range(1, 101)]
        with patch.object(api, 'request', side_effect=[batch, batch]):
            with self.assertRaises(ValueError):
                api.listing('/releases')

    def test_missing_backup_blocks_deletion(self):
        result = subprocess.CompletedProcess([], 0, stdout='[[]]')
        with patch.object(retention.subprocess, 'run', return_value=result):
            with self.assertRaisesRegex(ValueError, '备份缺失'):
                retention.backup_check([(release(8), release(8)['attachments'][0])])

    def test_backup_requires_original_binary_and_checksums(self):
        row = release(8)
        assets = [{'name': n.removesuffix('.gz'), 'state': 'uploaded', 'size': 10}
                  for n in retention.REQUIRED]
        result = subprocess.CompletedProcess([], 0, stdout=json.dumps([[{
            'tag_name': row['tag_name'], 'draft': False, 'prerelease': False, 'assets': assets}]]))
        with patch.object(retention.subprocess, 'run', return_value=result):
            retention.backup_check([(row, a) for a in row['attachments']])

    def test_http_error_is_not_an_empty_inventory(self):
        api = retention.API('/unused')
        result = subprocess.CompletedProcess([], 0, stdout='[]\n403')
        with patch.object(retention.subprocess, 'run', return_value=result):
            with self.assertRaises(RuntimeError):
                api.listing('/releases')

    def test_no_deletions_skips_backup_check_and_reinventory(self):
        rows = [release(i) for i in (9, 10, 11)]
        with patch.object(retention, 'API') as api_cls, \
                patch.object(retention, 'backup_check') as backup_mock, \
                patch.object(retention.sys, 'argv', ['gitee_retention.py', 'v0.1.11', '--auth-header', 'h', '--apply']):
            api = api_cls.return_value
            api.repo = 'jimdeng891/weclaw'
            api.request.return_value = {'full_name': 'jimdeng891/weclaw'}
            api.inventory.return_value = rows
            retention.main()
        backup_mock.assert_not_called()
        self.assertEqual(api.inventory.call_count, 1)

    def test_download_count_drift_does_not_abort_apply(self):
        row8 = release(8)
        initial = [dict(row8, attachments=[dict(a, download_count=1) for a in row8['attachments']])]
        for i in (9, 10, 11):
            initial.append(release(i))
        refreshed = [dict(row8, attachments=[dict(a, download_count=9) for a in row8['attachments']])]
        for i in (9, 10, 11):
            refreshed.append(release(i))
        deleted_row8 = [release(i) for i in (9, 10, 11)]

        with patch.object(retention, 'API') as api_cls, \
                patch.object(retention, 'backup_check') as backup_mock, \
                patch.object(retention.sys, 'argv', ['gitee_retention.py', 'v0.1.11', '--auth-header', 'h', '--apply']):
            api = api_cls.return_value
            api.repo = 'jimdeng891/weclaw'

            def fake_request(path, method='GET'):
                if path == '':
                    return {'full_name': 'jimdeng891/weclaw'}
                if method == 'GET':
                    attach_id = int(path.rsplit('/', 1)[-1])
                    for a in row8['attachments']:
                        if a['id'] == attach_id:
                            return {'id': a['id'], 'name': a['name'], 'size': a['size']}
                return {}

            api.request.side_effect = fake_request
            api.inventory.side_effect = [initial, refreshed, deleted_row8]
            retention.main()

        backup_mock.assert_called_once()
        delete_calls = [c for c in api.request.call_args_list if len(c.args) > 1 and c.args[1] == 'DELETE']
        self.assertEqual(len(delete_calls), len(retention.REQUIRED))


if __name__ == '__main__':
    unittest.main()
