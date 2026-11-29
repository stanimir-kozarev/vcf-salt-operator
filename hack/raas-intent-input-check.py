import http.cookiejar
import json
import os
import ssl
import sys
import time
import urllib.request

base = os.environ["RAAS_URL"].rstrip("/")
master_id = os.environ["RAAS_MASTER_ID"]
minion = sys.argv[1]
key = "operator_intent_hash"
sent = {key: {"vm": {"roles": "e2e-intent-input-nested"}}, "vm": {"roles": "e2e-intent-input-extra"}, "other": "x"}
ctx = ssl.create_default_context()
if os.environ.get("RAAS_INSECURE", "true") == "true":
    ctx = ssl._create_unverified_context()
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), urllib.request.HTTPCookieProcessor(jar))
opener.open(base + "/account/login").read()
headers = {"X-Xsrftoken": next(c.value for c in jar if c.name == "_xsrf"), "Content-Type": "application/json"}
login = {"username": os.environ["RAAS_USERNAME"], "password": os.environ["RAAS_PASSWORD"], "config_name": "internal"}
opener.open(urllib.request.Request(base + "/account/login", json.dumps(login).encode(), headers)).read()


def rpc(resource, method, **kwarg):
    body = json.dumps({"resource": resource, "method": method, "kwarg": kwarg}).encode()
    reply = json.loads(opener.open(urllib.request.Request(base + "/rpc", body, headers)).read())
    if reply.get("error"):
        sys.exit(f"{resource}.{method}: {reply['error']}")
    return reply["ret"]


def pillar_of(args):
    for a in args or []:
        if isinstance(a, dict) and "pillar" in a:
            return a["pillar"]
    return None


cluster = next(m["cluster_id"] for m in rpc("master", "get_master_presence")["results"] if m["master_id"] == master_id)
name = os.environ.get("RAAS_JOB", "vcf-salt-operator-state-highstate")
job = next(j for j in rpc("job", "get_jobs", name=name)["results"] if j["name"] == name)
jid = rpc("cmd", "route_cmd", job_uuid=job["uuid"], arg={"arg": [], "kwarg": {"pillar": sent}},
          tgt={cluster: {"tgt": "L@" + minion, "tgt_type": "compound"}})
for _ in range(60):
    time.sleep(5)
    ret = (rpc("ret", "get_jid", jid=jid) or {}).get(minion)
    if ret:
        pillar = pillar_of(ret.get("fun_args"))
        print(f"jid {jid} pillar {json.dumps(pillar)}")
        ok = isinstance(pillar, dict) and set(pillar) == {key} and isinstance(pillar[key], str)
        sys.exit(0 if ok else 1)
sys.exit(f"jid {jid}: no return from {minion} within 300 s")
