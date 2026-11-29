import fcntl
import importlib.util
import os
import pathlib
import tempfile
import threading
import time
import unittest

import salt.cache
import salt.config
import salt.crypt
import salt.key
import salt.version
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa

RUNNER = pathlib.Path(__file__).with_name("_runners") / "vcf_keys.py"
ID = "dev-ns-kzhhd.web-01"


def pem(key):
    return key.public_key().public_bytes(
        serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo
    ).decode()


def rsa_pub(bits=2048):
    return pem(rsa.generate_private_key(public_exponent=65537, key_size=bits))


class Events:
    def __init__(self):
        self.fired = []

    def fire_event(self, data, tag):
        self.fired.append((tag, data))
        return True

    def destroy(self):
        pass


class VcfKeysTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        root = self.tmp.name
        opts = salt.config.apply_master_config(
            {
                "root_dir": root,
                "pki_dir": os.path.join(root, "pki"),
                "cachedir": os.path.join(root, "cache"),
                "sock_dir": os.path.join(root, "sock"),
            }
        )
        for name in ("minions", "minions_pre", "minions_rejected", "minions_denied"):
            os.makedirs(os.path.join(opts["pki_dir"], name))
        os.makedirs(opts["cachedir"])
        self.opts = opts
        self.events = Events()
        events = self.events

        class RecordingKey(salt.key.Key):
            event = events

        self._get_key = salt.key.get_key
        salt.key.get_key = RecordingKey
        spec = importlib.util.spec_from_file_location("vcf_keys", RUNNER)
        self.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.mod)
        self.mod.__opts__ = opts
        self.mod.__context__ = {}

    def tearDown(self):
        salt.key.get_key = self._get_key
        self.tmp.cleanup()

    def cache(self):
        return self.mod._cache()

    def state(self, id_=ID):
        return (self.cache().fetch("keys", id_) or {}).get("state")

    def stored(self, id_=ID):
        return salt.crypt.clean_key(self.cache().fetch("keys", id_)["pub"])

    def refused(self, ret, reason):
        self.assertEqual(ret.get("refused"), reason)
        self.assertFalse(ret["changed"])
        self.assertEqual(self.mod.__context__.get("retcode"), 1)

    def test_preaccept_stores_key_and_fires_accept_event(self):
        pub = rsa_pub()
        ret = self.mod.preaccept(ID, pub)
        self.assertEqual(ret, {"id": ID, "changed": True, "replaced": None})
        self.assertEqual(self.state(), "accepted")
        self.assertEqual(self.stored(), salt.crypt.clean_key(pub))
        self.assertTrue(os.path.isfile(os.path.join(self.opts["pki_dir"], "minions", ID)))
        self.assertEqual(len(self.events.fired), 1)
        tag, data = self.events.fired[0]
        self.assertEqual(tag, "salt/key")
        self.assertEqual(data["act"], "accept")
        self.assertEqual(data["id"], ID)
        self.assertEqual(salt.crypt.clean_key(data["pub"]), salt.crypt.clean_key(pub))
        self.assertNotIn("retcode", self.mod.__context__)

    def test_preaccept_accepts_key_without_pem_lines(self):
        pub = rsa_pub()
        flat = "".join(pub.splitlines())
        self.assertTrue(self.mod.preaccept(ID, flat)["changed"])
        self.assertEqual(self.stored(), salt.crypt.clean_key(pub))

    def test_preaccept_same_key_again_is_no_change(self):
        pub = rsa_pub()
        self.mod.preaccept(ID, pub)
        self.events.fired.clear()
        self.assertEqual(self.mod.preaccept(ID, pub), {"id": ID, "changed": False})
        self.assertEqual(self.events.fired, [])

    def test_preaccept_refuses_when_other_key_accepted(self):
        first = rsa_pub()
        self.mod.preaccept(ID, first)
        self.events.fired.clear()
        self.refused(self.mod.preaccept(ID, rsa_pub()), "a different key is accepted for this id")
        self.assertEqual(self.stored(), salt.crypt.clean_key(first))
        self.assertEqual(self.events.fired, [])

    def test_preaccept_replaces_pending_key(self):
        self.cache().store("keys", ID, {"pub": rsa_pub(), "state": "pending"})
        pub = rsa_pub()
        ret = self.mod.preaccept(ID, pub)
        self.assertEqual(ret, {"id": ID, "changed": True, "replaced": "pending"})
        self.assertEqual(self.state(), "accepted")
        self.assertEqual(self.stored(), salt.crypt.clean_key(pub))

    def test_refuses_rsa_below_2048(self):
        for fun in (self.mod.preaccept, self.mod.delete):
            self.refused(fun(ID, rsa_pub(1024)), "public key is not RSA of at least 2048 bits")
        self.assertIsNone(self.state())

    def test_refuses_non_rsa_key(self):
        pub = pem(ec.generate_private_key(ec.SECP256R1()))
        self.refused(self.mod.preaccept(ID, pub), "public key is not RSA of at least 2048 bits")
        self.assertIsNone(self.state())

    def test_accepts_rsa_above_2048(self):
        self.assertTrue(self.mod.preaccept(ID, rsa_pub(3072))["changed"])

    def test_refuses_invalid_public_key(self):
        for pub in (None, "", "not a key", "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----"):
            self.refused(self.mod.preaccept(ID, pub), "invalid public key")
        self.assertIsNone(self.state())

    def test_refuses_invalid_minion_id(self):
        pub = rsa_pub()
        for id_ in (None, "", "vm*", "vm-[01]", "a,b", "G@os:Linux", "vm 01", "../minions/x", "a/b"):
            self.refused(self.mod.preaccept(id_, pub), "invalid minion id")
        self.assertEqual(self.events.fired, [])

    def test_delete_removes_matching_key(self):
        pub = rsa_pub()
        self.mod.preaccept(ID, pub)
        self.events.fired.clear()
        self.assertEqual(self.mod.delete(ID, pub), {"id": ID, "changed": True})
        self.assertIsNone(self.state())
        self.assertFalse(os.path.exists(os.path.join(self.opts["pki_dir"], "minions", ID)))
        self.assertEqual([d["act"] for _, d in self.events.fired], ["delete"])

    def test_delete_refuses_other_key(self):
        pub = rsa_pub()
        self.mod.preaccept(ID, pub)
        self.refused(self.mod.delete(ID, rsa_pub()), "the accepted key for this id is a different key")
        self.assertEqual(self.stored(), salt.crypt.clean_key(pub))

    def test_delete_leaves_pending_key(self):
        self.cache().store("keys", ID, {"pub": rsa_pub(), "state": "pending"})
        self.assertEqual(self.mod.delete(ID, rsa_pub()), {"id": ID, "changed": False})
        self.assertEqual(self.state(), "pending")

    def test_loads_on_salt_3008(self):
        self.assertIs(self.mod.__virtual__(), True)

    def test_refuses_to_load_before_salt_3008(self):
        current = salt.version.__saltstack_version__
        salt.version.__saltstack_version__ = salt.version.SaltStackVersion(3007, 12)
        try:
            self.assertEqual(
                self.mod.__virtual__(), (False, "vcf_keys needs Salt 3008 or later on the master")
            )
        finally:
            salt.version.__saltstack_version__ = current

    def test_delete_without_key_is_no_change(self):
        self.assertEqual(self.mod.delete(ID, rsa_pub()), {"id": ID, "changed": False})

    def test_preaccept_after_delete_of_same_key_is_refused(self):
        pub = rsa_pub()
        self.mod.delete(ID, pub)
        self.refused(self.mod.preaccept(ID, pub), "this key was deleted for this id")
        self.assertIsNone(self.state())
        self.assertEqual(self.events.fired, [])

    def test_late_preaccept_after_key_was_deleted_is_refused(self):
        pub = rsa_pub()
        self.mod.preaccept(ID, pub)
        self.mod.delete(ID, pub)
        self.refused(self.mod.preaccept(ID, "".join(pub.splitlines())), "this key was deleted for this id")
        self.assertIsNone(self.state())

    def test_new_key_for_deleted_id_is_accepted(self):
        self.mod.delete(ID, rsa_pub())
        self.assertTrue(self.mod.preaccept(ID, rsa_pub())["changed"])
        self.assertTrue(self.mod.preaccept(ID + "-other", rsa_pub())["changed"])

    def test_waits_for_another_call_holding_the_lock(self):
        fd = os.open(self.opts["cachedir"], os.O_RDONLY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            call = threading.Thread(target=self.mod.preaccept, args=(ID, rsa_pub()))
            call.start()
            call.join(0.5)
            self.assertTrue(call.is_alive())
            self.assertIsNone(self.state())
            fcntl.flock(fd, fcntl.LOCK_UN)
            call.join(10)
            self.assertFalse(call.is_alive())
            self.assertEqual(self.state(), "accepted")
        finally:
            os.close(fd)

    def test_refuses_when_the_lock_stays_taken(self):
        self.mod._LOCK_WAIT = 0.3
        pub = rsa_pub()
        fd = os.open(self.opts["cachedir"], os.O_RDONLY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            self.refused(self.mod.preaccept(ID, pub), "the key store is busy, try again")
            self.refused(self.mod.delete(ID, pub), "the key store is busy, try again")
            self.assertIsNone(self.state())
            fcntl.flock(fd, fcntl.LOCK_UN)
            self.assertTrue(self.mod.preaccept(ID, pub)["changed"])
        finally:
            os.close(fd)

    def deleted(self):
        return salt.cache.Cache(self.opts)

    def test_delete_prunes_records_older_than_a_day(self):
        old, fresh = rsa_pub(), rsa_pub()
        now = int(time.time())
        self.deleted().store("vcf_keys_deleted", "gone", {"a": now - 86400})
        self.deleted().store("vcf_keys_deleted", "mixed", {"a": now - 90000, "b": now - 60})
        self.mod.delete(ID, old)
        self.assertNotIn("gone", self.deleted().list("vcf_keys_deleted"))
        self.assertEqual(self.deleted().fetch("vcf_keys_deleted", "mixed"), {"b": now - 60})
        self.mod.delete(ID, fresh)
        self.refused(self.mod.preaccept(ID, old), "this key was deleted for this id")
        self.refused(self.mod.preaccept(ID, fresh), "this key was deleted for this id")

    def test_builds_the_caches_before_taking_the_lock(self):
        held = []
        build = self.mod._cache

        def probing():
            fd = os.open(self.opts["cachedir"], os.O_RDONLY)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                fcntl.flock(fd, fcntl.LOCK_UN)
            except BlockingIOError:
                held.append(True)
            finally:
                os.close(fd)
            return build()

        self.mod._cache = probing
        pub = rsa_pub()
        self.mod.preaccept(ID, pub)
        self.mod.delete(ID, pub)
        self.assertEqual(held, [])


MODULE = pathlib.Path(__file__).with_name("_modules") / "vcf_keys.py"
CHALLENGE = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"


class VcfKeysProveTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        pki = os.path.join(self.tmp.name, "pki")
        os.makedirs(pki)
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        with open(os.path.join(pki, "minion.pem"), "wb") as f:
            f.write(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.TraditionalOpenSSL,
                                      serialization.NoEncryption()))
        self.pub = os.path.join(pki, "minion.pub")
        with open(self.pub, "w") as f:
            f.write(pem(key))
        spec = importlib.util.spec_from_file_location("vcf_keys_module", MODULE)
        self.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.mod)
        self.mod.__opts__ = {"pki_dir": pki, "id": ID}
        self._sign = salt.crypt.sign_message

    def tearDown(self):
        salt.crypt.sign_message = self._sign
        self.tmp.cleanup()

    def verifies(self, ret, message):
        import base64

        return salt.crypt.verify_signature(self.pub, message.encode(), base64.b64decode(ret["sig"]), algorithm=ret["alg"])

    def test_signs_the_id_and_challenge_with_the_minion_key(self):
        ret = self.mod.prove(CHALLENGE)
        self.assertEqual(ret["id"], ID)
        self.assertEqual(ret["alg"], "PKCS1v15-SHA224")
        self.assertTrue(self.verifies(ret, "vcf-salt-operator:{}:{}".format(ID, CHALLENGE)))
        self.assertFalse(self.verifies(ret, "vcf-salt-operator:other.web-01:{}".format(CHALLENGE)))

    def test_refuses_where_salt_cannot_sign_with_sha224(self):
        import salt.exceptions

        sign = self._sign
        salt.crypt.sign_message = lambda path, message, passphrase=None: sign(path, message)
        with self.assertRaisesRegex(salt.exceptions.CommandExecutionError, "Salt 3008"):
            self.mod.prove(CHALLENGE)

    def test_refuses_a_challenge_that_is_not_64_hex_characters(self):
        import salt.exceptions

        for bad in ("", "abc", CHALLENGE.upper(), CHALLENGE + "0", "x" * 64, 42, None):
            with self.assertRaises(salt.exceptions.CommandExecutionError, msg=repr(bad)):
                self.mod.prove(bad)


if __name__ == "__main__":
    unittest.main()
