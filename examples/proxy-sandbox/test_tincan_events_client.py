import importlib.util
import pathlib
import unittest

spec = importlib.util.spec_from_file_location(
    "client", pathlib.Path(__file__).with_name("tincan_events_client.py"))
client = importlib.util.module_from_spec(spec)
spec.loader.exec_module(client)


class EventKeyTest(unittest.TestCase):
    def test_clarification_rounds_differ(self):
        a = {"data": {"request_id": "r1", "updated_at": "2026-12-18T00:00:00Z"}}
        b = {"data": {"request_id": "r1", "updated_at": "2026-12-18T01:00:00Z"}}
        self.assertNotEqual(client.event_key("request.needs_input", a),
                            client.event_key("request.needs_input", b))

    def test_requeues_differ(self):
        base = {"request_id": "r1", "queued_at": "2026-12-18T00:00:00Z"}
        a = {"data": {**base, "rev": 1}}
        b = {"data": {**base, "rev": 2}}
        self.assertNotEqual(client.event_key("inbox.request", a),
                            client.event_key("inbox.request", b))

    def test_same_occurrence_same_key(self):
        e = {"data": {"request_id": "r1", "queued_at": "t", "rev": 1}}
        self.assertEqual(client.event_key("inbox.request", e),
                         client.event_key("inbox.request", dict(e)))


if __name__ == "__main__":
    unittest.main()
