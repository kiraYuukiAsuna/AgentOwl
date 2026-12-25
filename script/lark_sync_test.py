import json
import subprocess
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import lark_sync as sync


def response(data, code=0):
    return subprocess.CompletedProcess([], code, json.dumps(data).encode(), b"")


@patch("lark_sync.time.sleep")
@patch("lark_sync.subprocess.run")
class CollectorTest(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(timeout=10, profile="dev", download_resources=False)
        self.plan = {"start": "2026-12-01T00:00:00Z", "end": "2026-12-02T00:00:00Z"}

    @patch.dict("os.environ", DATABASE_URL="private", ENCRYPTION_KEY_FILE="private")
    def test_pagination_and_identity(self, run, sleep):
        for thread in (None, "omt_x"):
            run.reset_mock()
            run.side_effect = [
                response({"ok": True, "identity": "user",
                          "data": {"messages": [{"message_id": "om_1"}], "has_more": True, "page_token": "next"},
                          "meta": {"pagination": {"complete": False, "next_token": "next"}}}),
                response({"messages": [{"message_id": "om_2"}], "has_more": False}),
            ]
            messages = list(sync.pages(self.args, "oc_x", self.plan, thread))
            self.assertEqual([m["message_id"] for m in messages], ["om_1", "om_2"])
            for call in run.call_args_list:
                cmd = call.args[0]
                self.assertEqual(cmd[:4], ["lark-cli", "--profile", "dev", "im"])
                self.assertEqual(cmd[4], "+threads-messages-list" if thread else "+chat-messages-list")
                self.assertEqual(cmd[cmd.index("--as") + 1], "user")
                self.assertEqual(cmd[cmd.index("--page-limit") + 1], "100")
                self.assertEqual("--start" in cmd, not thread)
                self.assertIn("--no-reactions", cmd)
                self.assertNotIn("--download-resources", cmd)
                self.assertEqual(call.kwargs["env"]["TZ"], "UTC")
                self.assertNotIn("DATABASE_URL", call.kwargs["env"])
                self.assertNotIn("ENCRYPTION_KEY_FILE", call.kwargs["env"])
            self.assertEqual(cmd[-2:], ["--page-token", "next"])
            self.assertEqual(messages[-1].get("thread_id"), thread)

    def test_stop_on_auth_failure(self, run, sleep):
        run.return_value = response({"appId": "cli_x", "identity": "bot", "identities": {
            "bot": {"available": True}, "user": {"available": False, "status": "missing"}}})
        with self.assertRaisesRegex(sync.SyncError, "lark-cli auth login"):
            sync.user_app(self.args)
        error = {"ok": False, "error": {"message": "need_user_authorization"}}
        for result in (response(error), response(error, 3), response({"code": 99991677}),
                       response({"code": "need_user_authorization"})):
            run.return_value = result
            with self.assertRaisesRegex(sync.SyncError, "lark-cli auth login"):
                list(sync.pages(self.args, "oc_x", self.plan))

    def test_incomplete_or_wrong_source(self, run, sleep):
        page = {"messages": [], "has_more": True}
        for bad in [page, {"messages": []}, dict(page, identity="bot"), dict(page, has_more=False,
                    messages=[{"message_id": "om_x", "chat_id": "oc_other"}]),
                    dict(page, has_more=False, meta={"pagination": {"complete": False}})]:
            run.return_value = response(bad)
            with self.assertRaises(sync.SyncError):
                list(sync.pages(self.args, "oc_x", self.plan))
        run.side_effect = [response(dict(page, page_token="repeat"))] * 2
        with self.assertRaisesRegex(sync.SyncError, "游标"):
            list(sync.pages(self.args, "oc_x", self.plan))
        run.side_effect = subprocess.TimeoutExpired("lark-cli", 10)
        with self.assertRaisesRegex(sync.SyncError, "超时"):
            list(sync.pages(self.args, "oc_x", self.plan))

    def test_download_folder(self, run, sleep):
        self.args.download_resources = True
        run.side_effect = [
            response({"messages": [{"message_id": "om_f", "msg_type": "folder",
                                    "content": '<folder key="fld_x"/>'}], "has_more": False}),
            response({"data": {"items": [{"is_folder": True, "children": [{"file_key": "file_x"}]}]}}),
            response({"ok": True}),
        ]
        msg, = sync.pages(self.args, "oc_x", self.plan)
        self.assertEqual(msg["resources"][0]["key"], "file_x")
        self.assertIn("--download-resources", run.call_args_list[0].args[0])
        self.assertIn("--recursive", run.call_args_list[1].args[0])
        for call in run.call_args_list:
            cmd = call.args[0]
            self.assertEqual(cmd[cmd.index("--as") + 1], "user")


if __name__ == "__main__":
    unittest.main()
