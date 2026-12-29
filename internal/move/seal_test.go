package move

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestSealsSoOnlyTheSlotKeyOpens(t *testing.T) {
	slot, _ := ecdh.X25519().GenerateKey(rand.Reader)
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)

	sealed, err := Seal(base64.StdEncoding.EncodeToString(slot.PublicKey().Bytes()), []byte("PDS_HOSTNAME=pds.example.com\n"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := open(slot.Bytes(), sealed)
	if err != nil || string(plain) != "PDS_HOSTNAME=pds.example.com\n" {
		t.Fatalf("got %q %v", plain, err)
	}
	if _, err := open(other.Bytes(), sealed); err == nil {
		t.Fatal("opened with another key")
	}
}

func TestReadsAnEnvFile(t *testing.T) {
	env := ParseEnv("# comment\nPDS_HOSTNAME=pds.example.com\nexport PDS_ADMIN_PASSWORD=\"a b\"\n\nPDS_X='y'\nbroken\n")
	if env["PDS_HOSTNAME"] != "pds.example.com" || env["PDS_ADMIN_PASSWORD"] != "a b" || env["PDS_X"] != "y" || len(env) != 3 {
		t.Fatalf("got %v", env)
	}
}

func TestSealsOnlyTheValuesProtobaseReads(t *testing.T) {
	env := "# installer\nPDS_HOSTNAME=pds.example.com\nPDS_JWT_SECRET=\"jwt secret\"\nPDS_EMAIL_SMTP_URL=smtps://user:pass@mail.example.com\nPDS_BLOBSTORE_S3_SECRET_ACCESS_KEY=s3secret\nPDS_ADMIN_PASSWORD=admin\nPDS_PLC_ROTATION_KEY_K256_PRIVATE_KEY_HEX=abcd\nPDS_INVITE_REQUIRED=false\n"
	want := "PDS_HOSTNAME=pds.example.com\nPDS_JWT_SECRET=jwt secret\nPDS_ADMIN_PASSWORD=admin\nPDS_PLC_ROTATION_KEY_K256_PRIVATE_KEY_HEX=abcd\nPDS_INVITE_REQUIRED=false\n"
	if got := SealableEnv(env); got != want {
		t.Fatalf("got %q", got)
	}
}
