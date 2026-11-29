import contextlib
import fcntl
import hashlib
import os
import time

import salt.cache
import salt.crypt
import salt.key
import salt.utils.event
import salt.utils.verify
import salt.version
from cryptography.hazmat.primitives.asymmetric import rsa

_GLOB = set("*?[]!,@ \t\n")
_HEAD = "-----BEGIN PUBLIC KEY-----"
_FOOT = "-----END PUBLIC KEY-----"
_MIN_BITS = 2048
_MIN_SALT = 3008
_DELETED = "vcf_keys_deleted"
_LOCK_WAIT = 30
_KEEP_DELETED = 86400
_BUSY = "the key store is busy, try again"


def __virtual__():
    if salt.version.__saltstack_version__.major < _MIN_SALT:
        return False, "vcf_keys needs Salt 3008 or later on the master"
    return True


def _refuse(id_, reason):
    __context__["retcode"] = 1
    return {"id": id_, "changed": False, "refused": reason}


def _clean(id_, pub):
    if not isinstance(id_, str) or not id_ or _GLOB & set(id_):
        return None, "invalid minion id"
    if not salt.utils.verify.valid_id(__opts__, id_):
        return None, "invalid minion id"
    if not isinstance(pub, str):
        return None, "invalid public key"
    body = "".join(pub.replace(_HEAD, "").replace(_FOOT, "").split())
    pem = "\n".join([_HEAD] + [body[i : i + 64] for i in range(0, len(body), 64)] + [_FOOT])
    try:
        key = salt.crypt.PublicKey.from_str(pem).key
    except Exception:
        return None, "invalid public key"
    if not isinstance(key, rsa.RSAPublicKey) or key.key_size < _MIN_BITS:
        return None, "public key is not RSA of at least 2048 bits"
    return salt.crypt.clean_key(pem), None


def _cache():
    return salt.cache.Cache(__opts__, driver=__opts__["keys.cache_driver"])


@contextlib.contextmanager
def _locked():
    fd = os.open(__opts__["cachedir"], os.O_RDONLY)
    try:
        deadline = time.monotonic() + _LOCK_WAIT
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise TimeoutError(_BUSY) from None
                time.sleep(0.1)
        yield
    finally:
        os.close(fd)


def _digest(pub):
    return hashlib.sha256(pub.encode()).hexdigest()


def preaccept(id_, pub):
    pub, reason = _clean(id_, pub)
    if reason:
        return _refuse(id_, reason)
    try:
        deleted, cache = salt.cache.Cache(__opts__), _cache()
        with _locked():
            return _preaccept(id_, pub, deleted, cache)
    except TimeoutError:
        return _refuse(id_, _BUSY)


def _preaccept(id_, pub, deleted, cache):
    if _digest(pub) in (deleted.fetch(_DELETED, id_) or {}):
        return _refuse(id_, "this key was deleted for this id")
    cur = cache.fetch("keys", id_) or {}
    if cur.get("state") == "accepted":
        if salt.crypt.clean_key(cur["pub"]) == pub:
            return {"id": id_, "changed": False}
        return _refuse(id_, "a different key is accepted for this id")
    cache.store("keys", id_, {"pub": pub + "\n", "state": "accepted"})
    with salt.key.get_key(__opts__) as skey:
        skey.event.fire_event(
            {"result": True, "act": "accept", "id": id_, "pub": pub + "\n"},
            salt.utils.event.tagify(prefix="key"),
        )
    return {"id": id_, "changed": True, "replaced": cur.get("state")}


def delete(id_, pub):
    pub, reason = _clean(id_, pub)
    if reason:
        return _refuse(id_, reason)
    try:
        deleted, cache = salt.cache.Cache(__opts__), _cache()
        with _locked():
            return _delete(id_, pub, deleted, cache)
    except TimeoutError:
        return _refuse(id_, _BUSY)


def _prune(deleted, now):
    for other in deleted.list(_DELETED):
        seen = deleted.fetch(_DELETED, other) or {}
        kept = {k: t for k, t in seen.items() if now - t < _KEEP_DELETED}
        if not kept:
            deleted.flush(_DELETED, other)
        elif kept != seen:
            deleted.store(_DELETED, other, kept)


def _delete(id_, pub, deleted, cache):
    now = int(time.time())
    _prune(deleted, now)
    seen = deleted.fetch(_DELETED, id_) or {}
    seen[_digest(pub)] = now
    deleted.store(_DELETED, id_, seen)
    cur = cache.fetch("keys", id_) or {}
    if cur.get("state") != "accepted":
        return {"id": id_, "changed": False}
    if salt.crypt.clean_key(cur["pub"]) != pub:
        return _refuse(id_, "the accepted key for this id is a different key")
    with salt.key.get_key(__opts__) as skey:
        skey.delete_key(match_dict={"minions": [id_]})
    return {"id": id_, "changed": True}
