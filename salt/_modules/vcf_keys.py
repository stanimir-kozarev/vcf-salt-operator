import base64
import os
import re

import salt.crypt
import salt.exceptions

__virtualname__ = "vcf_keys"

_CHALLENGE = re.compile(r"[0-9a-f]{64}")


def __virtual__():
    return __virtualname__


def prove(challenge):
    if not isinstance(challenge, str) or not _CHALLENGE.fullmatch(challenge):
        raise salt.exceptions.CommandExecutionError("challenge must be 64 lower-case hex characters")
    pem = os.path.join(__opts__["pki_dir"], "minion.pem")
    message = "vcf-salt-operator:{}:{}".format(__opts__["id"], challenge).encode()
    try:
        sig = salt.crypt.sign_message(pem, message, algorithm="PKCS1v15-SHA224")
    except TypeError:
        raise salt.exceptions.CommandExecutionError("vcf_keys.prove needs Salt 3008 or later, which signs with PKCS1v15-SHA224")
    return {"id": __opts__["id"], "alg": "PKCS1v15-SHA224", "sig": base64.b64encode(sig).decode()}
