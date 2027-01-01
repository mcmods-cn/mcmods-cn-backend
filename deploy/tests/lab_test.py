import hashlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import yaml

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0,str(ROOT/"local-lab"))
import lab
import chaos


class Lab(unittest.TestCase):
    def test_snapshots_secret_arguments_and_limits(self):
        for name, items in lab.snapshots().items():
            static = ROOT/"deploy/overlays/local-dev"/name
            self.assertEqual(list(yaml.safe_load_all(static.read_text(encoding="utf8"))),items)
        for dep in lab.deps():
            if dep["kind"]=="StatefulSet":
                c = dep["spec"]["template"]["spec"]["containers"][0]
                self.assertNotIn("$(",str(c.get("args",[])))
        production = (ROOT/"deploy/base/maintenance.yaml").read_text()
        for directive in ["client_max_body_size 12m;", "location = /api/site-logo { client_max_body_size 8m;"]:
            self.assertIn(directive,production)
            self.assertIn(directive,lab.GATEWAY)
        for route, limit in (("= /api/v1/blueprints/uploads/content", "32m"),
                             ("~ ^/api/v1/mods/[^/]+/catalog-imports/uploads/content$", "128m")):
            for gateway in (production, lab.GATEWAY):
                location = gateway.split("location " + route + " {", 1)[1].split("}", 1)[0]
                self.assertIn("client_max_body_size " + limit + ";", location)
                self.assertIn("proxy_request_buffering off;", location)
                self.assertIn("proxy_pass http://api:8080;", location)
        self.assertNotIn("1g",lab.GATEWAY.split("server_name objects.")[0].rsplit("server {",1)[0])

    def test_gateway_expect_continue_boundaries(self):
        with patch.object(lab.ssl,"create_default_context") as tls,patch.object(lab.socket,"create_connection"):
            sock=tls.return_value.wrap_socket.return_value.__enter__.return_value
            stream=sock.makefile.return_value.__enter__.return_value
            stream.readline.side_effect=[b"HTTP/1.1 100 Continue",b"HTTP/1.1 413 Too Large"]*2
            lab.check_body_limits()
            self.assertEqual(sock.sendall.call_count,4)
            for call,size in zip(sock.sendall.call_args_list,[12582912,12582913,8388608,8388609]):
                self.assertIn(f"Content-Length: {size}".encode(),call.args[0])
            stream.readline.side_effect=[b"HTTP/1.1 100 Continue"]*2
            with self.assertRaises(RuntimeError):
                lab.check_body_limits()

    def test_queue_all_durables_and_subjects(self):
        p = lab.CONF["NATS_SUBJECT_PREFIX"]
        def consumer(name, subject):
            return dict(name=name,config=dict(filter_subject=subject,ack_policy="explicit"))
        main = [consumer(k,p+"."+v) for k,v in lab.TASKS.items()]
        dlq = [consumer(p+"-dead-letter-recovery",p+".dead-letter.>"),
               consumer(p+"-max-deliveries","$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.MCMODS_TASKS.>")]
        report = dict(account_details=[dict(stream_detail=[dict(name="MCMODS_TASKS",consumer_detail=main),
            dict(name="MCMODS_TASKS_DLQ",consumer_detail=dlq)])])
        self.assertTrue(lab.queue_ready(report))
        for group in (main,dlq):
            item = group.pop()
            self.assertFalse(lab.queue_ready(report))
            group.append(item)
            with patch.dict(item["config"],ack_policy="none"):
                self.assertFalse(lab.queue_ready(report))

    def test_route_nonempty_full_pairs_and_stable_identity(self):
        def get(kind,*args):
            if kind=="deployment":
                return dict(spec=dict(replicas=2))
            if kind=="pod":
                return dict(metadata=dict(uid=args[0]),status=dict(podIP="127.0.0.1",
                    conditions=[dict(type="Ready",status="True")]))
            service=args[-1].split("=")[1]
            return dict(items=[dict(endpoints=[dict(conditions=dict(ready=True),addresses=["127.0.0.1"],
                targetRef=dict(kind="Pod",uid=service+i,name=service+i)) for i in ("1","2")])])
        with patch.object(lab,"check_body_limits"),patch.object(lab,"get_json",side_effect=get),patch.object(chaos,"k",return_value="12") as k,patch.object(chaos,"record") as record:
            chaos.routes()
            record.assert_called_with("route-coverage",pairs=4,services=2)
            self.assertEqual(k.call_count,2)
        with patch.object(lab,"get_json",side_effect=[get("deployment"),dict(items=[])]), self.assertRaises(RuntimeError):
            chaos.routes()

    def test_ambiguous_complete_and_copy_cleanup_retries_independently(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/"receipt"
            key,target="retry-"+"1"*16,"synthetic-"+"2"*16
            path.write_text(json.dumps(dict(key=key,uid="upload",target=target,size=4,
                                       sha256=hashlib.sha256(b"body").hexdigest())))
            d=Mock()
            present={key,target,"upload"}
            d.request.side_effect=lambda method,path,**kw: (200 if ("upload" if kw else path.split("/")[-1]) in present else 404,)
            d.read.return_value=b"body"
            d.head.return_value=(4,"provider")
            def delete(name,tag):
                if name==target:
                    raise RuntimeError()
                present.remove(name)
            d.delete.side_effect=delete
            d.abort.side_effect=lambda k,uid: present.remove(uid)
            with self.assertRaises(RuntimeError):
                chaos.cleanup_upload(d,path)
            self.assertEqual(present,{target})
            self.assertTrue(path.exists())
            d.delete.side_effect=lambda name,tag:present.remove(name)
            d.read.return_value=b"evil"
            with self.assertRaises(RuntimeError):
                chaos.cleanup_upload(d,path)
            self.assertIn(target,present)
            d.read.return_value=b"body"
            chaos.cleanup_upload(d,path)
            self.assertFalse(path.exists())

    def test_recovery_refuses_identity_drift_and_suite_cleans_on_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            with patch.multiple(lab,STATE=root,INTENT=root/"intent",OWNER=root/"owner",KCFG=root/"kcfg"):
                def up(*args):
                    lab.INTENT.write_text(json.dumps(dict(name="foreign")))
                with patch.object(lab,"up",side_effect=up),patch.object(lab,"down") as down,patch.object(chaos,"run_case",side_effect=ValueError()):
                    with self.assertRaises(ValueError):
                        chaos.suite(False)
                    down.assert_called_once_with(recover=True)
                with self.assertRaises(RuntimeError),patch.object(lab,"call") as call:
                    lab.recover_identity()
                call.assert_not_called()
