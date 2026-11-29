package salt

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
)

const (
	SyncModulesFun = "saltutil.sync_modules"
	KeyProofFun    = "vcf_keys.prove"
)

var ErrKeyNotHeld = errors.New("the minion answering for this ID does not hold the operator's key")

func NewKeyProofChallenge() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("key proof challenge: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func KeyProofMessage(minionID, challenge string) []byte {
	return []byte("vcf-salt-operator:" + minionID + ":" + challenge)
}

func VerifyKeyProof(pubPEM, minionID, challenge string, ret json.RawMessage) error {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return errors.New("key proof: the recorded public key is not PEM")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("key proof: the recorded public key: %w", err)
	}
	pub, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return errors.New("key proof: the recorded public key is not RSA")
	}
	var proof struct {
		ID  string `json:"id"`
		Alg string `json:"alg"`
		Sig string `json:"sig"`
	}
	if err := json.Unmarshal(ret, &proof); err != nil || proof.Sig == "" {
		return fmt.Errorf("key proof: no proof in the answer: %.200s", ret)
	}
	sig, err := base64.StdEncoding.DecodeString(proof.Sig)
	if err != nil {
		return fmt.Errorf("key proof: no proof in the answer, the signature is not base64: %w", err)
	}
	msg := KeyProofMessage(minionID, challenge)
	var hash crypto.Hash
	var digest []byte
	switch proof.Alg {
	case "PKCS1v15-SHA224":
		d := sha256.Sum224(msg)
		hash, digest = crypto.SHA224, d[:]
	case "PKCS1v15-SHA1":
		return errors.New("key proof: the minion signed with PKCS1v15-SHA1, which is refused, " +
			"the minion needs Salt 3008 or later, or set keyProof: off on this connection")
	default:
		return fmt.Errorf("key proof: unsupported signature algorithm %q", proof.Alg)
	}
	if proof.ID != minionID {
		return fmt.Errorf("%w: it answered as %q", ErrKeyNotHeld, proof.ID)
	}
	if err := rsa.VerifyPKCS1v15(pub, hash, digest, sig); err != nil {
		return ErrKeyNotHeld
	}
	return nil
}
