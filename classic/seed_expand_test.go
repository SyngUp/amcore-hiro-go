package classic

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestSeedExpandGoldenVectors(t *testing.T) {
	out, err := DeriveSeed(make([]byte, 16), make([]byte, 384), make([]byte, 60), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(out)
	if hex.EncodeToString(sum[:]) != "6eac89a7502a3217cbf0ab16c4219f1e298eb86b064040c405f50756817dbde7" {
		t.Fatalf("zeros vector = %x", sum)
	}
	x := make([]byte, 16)
	for i := range x {
		x[i] = byte(i)
	}
	c := make([]byte, 384)
	for i := range c {
		c[i] = byte(i)
	}
	k := make([]byte, 60)
	for i := range k {
		k[i] = byte(i)
	}
	const mask = uint64(0x3A2623BB4DD32B71)
	out, err = DeriveSeed(x, c, k, 0x01020304^mask, 0x1122334455^mask)
	if err != nil {
		t.Fatal(err)
	}
	sum = sha256.Sum256(out)
	if hex.EncodeToString(sum[:]) != "c461ed1ccd5d6f87fb73c15149d7b1b907f5df25443f7304a1ef666d057a680e" {
		t.Fatalf("ramp vector = %x", sum)
	}
}
