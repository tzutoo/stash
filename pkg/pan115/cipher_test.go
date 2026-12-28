package pan115

import (
	"bytes"
	"testing"
)

// Note: rsaEncryptPayload/rsaDecryptPayload are not inverses of each other
// (requests are pubkey-encrypted for the server; responses are
// private-encrypted and pubkey-decrypted by the client). The full-duplex
// flow is covered by the fake-proapi tests in pan115_test.go using a
// generated test keypair.

func TestCipherXORChunking(t *testing.T) {
	// p115cipher.xor is not plain repeating-key XOR when len%4 != 0 and the
	// remainder chunk is followed by more data (key restarts per chunk).
	src := []byte{0, 0, 0, 0, 0}
	key := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	got := cipherXOR(src, key)
	want := []byte{1, 1, 2, 3, 4} // first byte key[0], then key[0..3] for the rest
	if !bytes.Equal(got, want) {
		t.Fatalf("cipherXOR = %v, want %v", got, want)
	}
}
