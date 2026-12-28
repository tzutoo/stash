package pan115

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
)

// This file ports the p115cipher (MIT) payload cipher used by 115 app APIs
// such as /android/2.0/video/play: XOR layers with static keys, reversed
// bytes, then raw 1024-bit RSA with PKCS1v15-style padding, base64-wrapped.

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

var rsaModulus, _ = new(big.Int).SetString(rsaModulusDecimal, 10)

func rsaPub() *rsa.PublicKey {
	return &rsa.PublicKey{N: rsaModulus, E: int(rsaExponent)}
}

// cipherXOR replicates p115cipher.util.xor exactly, including its chunking:
// an initial partial chunk of len(src)%4 bytes, then chunks of len(key)
// bytes with the key restarting at each chunk boundary.
func cipherXOR(src, key []byte) []byte {
	out := make([]byte, 0, len(src))
	r := len(src) & 3
	if r > 0 {
		for i := 0; i < r; i++ {
			out = append(out, src[i]^key[i])
		}
	}
	for start := r; start < len(src); {
		end := start + len(key)
		if end > len(src) {
			end = len(src)
		}
		for i := start; i < end; i++ {
			out = append(out, src[i]^key[i-start])
		}
		start = end
	}
	return out
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}

func rsaGenKey(randKey []byte, skLen int) []byte {
	out := make([]byte, skLen)
	length := skLen * (skLen - 1)
	index := 0
	for i := 0; i < skLen; i++ {
		x := byte((int(randKey[i]) + int(cipherGKts[index])) & 0xff)
		out[i] = cipherGKts[length] ^ x
		length -= skLen
		index += skLen
	}
	return out
}

func rsaEncryptWithPubkey(data []byte) ([]byte, error) {
	pub := rsaPub()
	var out []byte
	for start := 0; start < len(data); {
		end := start + 117 // 128-byte block minus PKCS1v15 padding overhead
		if end > len(data) {
			end = len(data)
		}
		block, err := rsa.EncryptPKCS1v15(rand.Reader, pub, data[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, block...)
		start = end
	}
	return out, nil
}

func rsaDecryptWithPubkey(cipher []byte) ([]byte, error) {
	n := rsaModulus
	e := big.NewInt(rsaExponent)
	var out []byte
	for start := 0; start < len(cipher); {
		end := start + 128
		if end > len(cipher) {
			end = len(cipher)
		}
		c := new(big.Int).SetBytes(cipher[start:end])
		m := new(big.Int).Exp(c, e, n)
		b := m.Bytes()
		idx := bytes.IndexByte(b, 0)
		if idx < 0 {
			return nil, errors.New("pan115: rsa decrypt: padding separator not found")
		}
		out = append(out, b[idx+1:]...)
		start = end
	}
	return out, nil
}

// rsaEncryptPayload mirrors p115cipher.rsa_encrypt with the default rand key.
func rsaEncryptPayload(data []byte) (string, error) {
	tmp := cipherXOR(data, cipherRSAKey)
	reverseBytes(tmp)
	inner := make([]byte, 0, len(cipherRandKey)+len(tmp))
	inner = append(inner, cipherRandKey...)
	inner = append(inner, cipherXOR(tmp, cipherGKeyL)...)
	enc, err := rsaEncryptWithPubkey(inner)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(enc), nil
}

// rsaDecryptPayload mirrors p115cipher.rsa_decrypt with the default rand key.
func rsaDecryptPayload(cipherB64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return nil, err
	}
	data, err := rsaDecryptWithPubkey(raw)
	if err != nil {
		return nil, err
	}
	if len(data) < 16 {
		return nil, errors.New("pan115: rsa decrypt: short payload")
	}
	keyL := rsaGenKey(data[:16], 12)
	tmp := cipherXOR(data[16:], keyL)
	reverseBytes(tmp)
	return cipherXOR(tmp, cipherRSAKey), nil
}
