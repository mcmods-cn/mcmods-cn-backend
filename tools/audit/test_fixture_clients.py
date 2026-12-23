import datetime as dt
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch
import urllib.error

import fixture_clients as clients
from verify_icc_color_equivalence import color_chart

spec = importlib.util.spec_from_file_location("observe",Path(__file__).parent/"final-game/observe.py")
observe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(observe)


class Observer(unittest.TestCase):
    def test_stream_evidence_is_scoped_and_acknowledged(self):
        requested = []
        def read(subject):
            requested.append(subject)
            if ".STREAM." in subject:
                return dict(config=dict(storage="file",name=subject.split(".")[-1]))
            stream,name = subject.split(".")[-2:]
            return dict(name=name,stream_name=stream,num_pending=0,num_ack_pending=0,num_redelivered=0,
                        delivered=dict(consumer_seq=1),ack_floor=dict(consumer_seq=1))
        check = lambda message,ok: self.assertTrue(ok,message)
        data = observe.stream_evidence("TASK",read,check)["streams"]
        self.assertEqual(len(data["TASK"]["consumers"]),3)
        self.assertEqual(len(data["TASK_DLQ"]["consumers"]),2)
        self.assertEqual(len(requested),7)
        for subject in requested:
            if subject.endswith(("dead-letter-recovery","max-deliveries")):
                self.assertIn(".TASK_DLQ.",subject)
        for change in [dict(stream_name="foreign"),dict(num_ack_pending=1),dict(ack_floor=dict(consumer_seq=0))]:
            with self.assertRaises(AssertionError):
                observe.stream_evidence("TASK",lambda s:read(s)|change,check)
        with self.assertRaises(TimeoutError):
            observe.stream_evidence("TASK",Mock(side_effect=TimeoutError()),check)

    def test_retirement_boundaries_recheck_and_observation_clock(self):
        first = dt.datetime.now(dt.timezone.utc)
        last = first + dt.timedelta(seconds=46)
        at = lambda delta:(first+dt.timedelta(seconds=delta)).isoformat()
        done = dict(status="completed",attempts=1,holdReason="",failureClass="",lastError="",
                    deletedAt=at(0),databaseNow=at(1),notBefore=at(0))
        pending = done | dict(status="pending",attempts=0,deletedAt=None,databaseNow=at(-30))
        query=Mock(side_effect=[pending,done])
        self.assertEqual(observe.retirement_sample(query,lambda:404,first,last)[0],done)
        self.assertEqual(query.call_count,2)
        for delta in (-1,47):
            with self.assertRaises(ValueError):
                observe.retirement_sample(lambda:done|dict(deletedAt=at(delta),databaseNow=at(48)),lambda:404,first,last)
        with self.assertRaises(ValueError):
            observe.retirement_sample(lambda:pending,lambda:404,first,last)
        with tempfile.TemporaryDirectory() as folder:
            wait=Mock()
            result=observe.watch_retirement(Mock(side_effect=[pending,done]),Mock(side_effect=[200,404]),
                first,last,50,Path(folder)/"log",clock=lambda:1,wait=wait)
            self.assertEqual(len(result),2)
            wait.assert_called_once_with(15)

    def test_exact_assets_and_import_membership(self):
        assets=[dict(purpose=x,path=x+".png") for x in ("item","fluid","mekanism_gas","background")]
        clients.check_assets(assets)
        for change in (dict(path="item.png"),dict(purpose="item")):
            with self.assertRaises(ValueError):
                clients.check_assets(assets[:3]+[assets[3]|change])
        clients.check_recipes(["a","b"],["b","a"],2)
        for ids in [["a","c"],["a","a"],["b"]]:
            with self.assertRaises(ValueError):
                clients.check_recipes(ids,["a","b"],2)

    def test_no_redirect_to_an_unowned_endpoint(self):
        runtime=dict(apiOrigin="http://127.0.0.1:8080",internalOSSOrigin="http://127.0.0.1:8081")
        for url in ["http://example.org:8080","http://name@127.0.0.1:8080","http://127.0.0.1:8080/path"]:
            with self.assertRaises(ValueError):
                clients.origin(url,"http")
        for target in ["http://127.0.0.1:8082/object","https://example.org/"]:
            error=urllib.error.HTTPError(runtime["apiOrigin"],307,"redirect",{"Location":target},io.BytesIO())
            with patch.object(clients.urllib.request,"build_opener") as opener,self.assertRaises(ValueError):
                opener.return_value.open.side_effect=error
                clients.read_api(runtime,"/api/v1/x",asset=True)
            opener.return_value.open.assert_called_once()

    def test_evidence_is_redacted_without_mutating_original_receipts(self):
        job = dict(upload_object_key="private-a", sealed_source_key="private-b", stored_object_key="private-c")
        data = dict(jobs=[job], deletions=[dict(key="private-a")])
        output = observe.safe_snapshot(data)
        self.assertNotIn("private-",str(output))
        self.assertEqual(job["upload_object_key"],"private-a")
        self.assertEqual(output["jobs"][0]["upload_object_key_SHA256"],output["deletions"][0]["keySHA256"])

    def test_unique_color_space(self):
        chart=color_chart()
        self.assertEqual(len(chart),len(set(chart)))
        self.assertTrue({(255,0,0),(0,255,0),(0,0,255),(1,1,1)}<=set(chart))
        self.assertGreater(len(chart),289)
