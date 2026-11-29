package salt

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
)

const DefaultMinionKeyBits = 3072

var MinionKeySizes = []int{2048, 3072, 4096}

func GenerateKeyPair(bits int) (*KeyPair, error) {
	if !slices.Contains(MinionKeySizes, bits) {
		return nil, fmt.Errorf("minion key size %d is not one of %v", bits, MinionKeySizes)
	}
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return nil, fmt.Errorf("generate minion key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("encode minion public key: %w", err)
	}
	return &KeyPair{
		Priv: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		Pub:  string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
	}, nil
}
