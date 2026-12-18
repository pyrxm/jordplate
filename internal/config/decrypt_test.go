package config

import (
	"bytes"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/zclconf/go-cty/cty"
)

// encryptArmored returns plaintext encrypted to r, in age's ASCII armor.
func encryptArmored(t *testing.T, plaintext string, r age.Recipient) string {
	t.Helper()
	var buf bytes.Buffer
	aw := armor.NewWriter(&buf)
	w, err := age.Encrypt(aw, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(plaintext)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func newX25519(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// passphraseCiphertext encrypts plaintext with passphrase "pw" at a low
// scrypt work factor so tests stay fast.
func passphraseCiphertext(t *testing.T, plaintext string) string {
	t.Helper()
	r, err := age.NewScryptRecipient("pw")
	if err != nil {
		t.Fatal(err)
	}
	r.SetWorkFactor(10)
	return encryptArmored(t, plaintext, r)
}

func callDecrypt(ids []age.Identity, dryRun bool, in string) (string, error) {
	v, err := decryptFunc(ids, dryRun).Call([]cty.Value{cty.StringVal(in)})
	if err != nil {
		return "", err
	}
	return v.AsString(), nil
}

func TestDecrypt_X25519(t *testing.T) {
	id := newX25519(t)
	got, err := callDecrypt([]age.Identity{id}, false, encryptArmored(t, "s3cr3t", id.Recipient()))
	if err != nil || got != "s3cr3t" {
		t.Fatalf("decrypt = %q, %v; want s3cr3t", got, err)
	}
}

func TestDecrypt_Passphrase(t *testing.T) {
	sid, err := age.NewScryptIdentity("pw")
	if err != nil {
		t.Fatal(err)
	}
	got, err := callDecrypt([]age.Identity{sid}, false, passphraseCiphertext(t, "s3cr3t"))
	if err != nil || got != "s3cr3t" {
		t.Fatalf("decrypt = %q, %v; want s3cr3t", got, err)
	}
}

func TestDecrypt_MixedIdentities(t *testing.T) {
	sid, err := age.NewScryptIdentity("pw")
	if err != nil {
		t.Fatal(err)
	}
	ids := []age.Identity{newX25519(t), sid}
	got, err := callDecrypt(ids, false, passphraseCiphertext(t, "s3cr3t"))
	if err != nil || got != "s3cr3t" {
		t.Fatalf("decrypt = %q, %v; want s3cr3t", got, err)
	}
}

func TestDecrypt_KeepsTrailingNewline(t *testing.T) {
	id := newX25519(t)
	got, err := callDecrypt([]age.Identity{id}, false, encryptArmored(t, "s3cr3t\n", id.Recipient()))
	if err != nil || got != "s3cr3t\n" {
		t.Fatalf("decrypt = %q, %v; want %q", got, err, "s3cr3t\n")
	}
}

func TestDecrypt_CRLF(t *testing.T) {
	id := newX25519(t)
	ct := strings.ReplaceAll(encryptArmored(t, "s3cr3t", id.Recipient()), "\n", "\r\n")
	got, err := callDecrypt([]age.Identity{id}, false, ct)
	if err != nil || got != "s3cr3t" {
		t.Fatalf("decrypt = %q, %v; want s3cr3t", got, err)
	}
}

func TestDecrypt_NoKey(t *testing.T) {
	id := newX25519(t)
	_, err := callDecrypt(nil, false, encryptArmored(t, "s3cr3t", id.Recipient()))
	if err == nil || !strings.Contains(err.Error(), "--age-identity") || !strings.Contains(err.Error(), "--age-passphrase-file") {
		t.Fatalf("err = %v, want hint naming both key flags", err)
	}
}

func TestDecrypt_WrongKey(t *testing.T) {
	ct := encryptArmored(t, "s3cr3t", newX25519(t).Recipient())
	_, err := callDecrypt([]age.Identity{newX25519(t)}, false, ct)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("err = %v, want an error without the plaintext", err)
	}
}

func TestDecrypt_NotArmoredDoesNotEchoInput(t *testing.T) {
	// A plaintext secret pasted where ciphertext belongs must not end up in
	// error output (and so in CI logs).
	_, err := callDecrypt([]age.Identity{newX25519(t)}, false, "hunter2-plaintext")
	if err == nil || !strings.Contains(err.Error(), "age -a") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v, want an 'age -a' hint without the input", err)
	}
}

func TestDecrypt_NonUTF8(t *testing.T) {
	id := newX25519(t)
	_, err := callDecrypt([]age.Identity{id}, false, encryptArmored(t, "\xff\xfe", id.Recipient()))
	if err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("err = %v, want UTF-8 error", err)
	}
}

func TestDecrypt_DryRunPlaceholder(t *testing.T) {
	got, err := callDecrypt(nil, true, encryptArmored(t, "s3cr3t", newX25519(t).Recipient()))
	if err != nil || got != "ENCRYPTED" {
		t.Fatalf("decrypt = %q, %v; want ENCRYPTED", got, err)
	}
}

func TestDecrypt_DryRunRejectsMalformed(t *testing.T) {
	ct := encryptArmored(t, "s3cr3t", newX25519(t).Recipient())
	noFooter := strings.Replace(ct, armor.Footer+"\n", "", 1)
	for name, in := range map[string]string{"not age": "not age", "no footer": noFooter} {
		if _, err := callDecrypt(nil, true, in); err == nil {
			t.Errorf("%s: dry-run accepted malformed input", name)
		}
	}
}

func TestDecrypt_LoadIndentedHeredoc(t *testing.T) {
	id := newX25519(t)
	ct := strings.TrimSuffix(encryptArmored(t, "s3cr3t", id.Recipient()), "\n")
	indented := "    " + strings.ReplaceAll(ct, "\n", "\n    ")
	dir := t.TempDir()
	path := writeHCL(t, dir, "locals {\n  s = decrypt(<<-EOT\n"+indented+"\n    EOT\n  )\n}\n")
	cfg, err := Load(path, Options{AgeIdentities: []age.Identity{id}})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Locals["s"].AsString(); got != "s3cr3t" {
		t.Errorf("local.s = %q, want s3cr3t", got)
	}
}

func TestDecrypt_FailureNamesValue(t *testing.T) {
	// With many secrets decrypted in one for expression, the error must say
	// which ciphertext failed. Its first armor line is unique per encryption.
	ct := encryptArmored(t, "s3cr3t", newX25519(t).Recipient())
	first := strings.Split(ct, "\n")[1]
	_, err := callDecrypt([]age.Identity{newX25519(t)}, false, ct)
	if err == nil || !strings.Contains(err.Error(), first) {
		t.Fatalf("err = %v, want it to quote the armor line %q", err, first)
	}
}

func TestDecrypt_NotArmoredHintsLayout(t *testing.T) {
	// The usual cause is indentation or folding, not a missing header.
	indented := "  " + strings.ReplaceAll(encryptArmored(t, "s3cr3t", newX25519(t).Recipient()), "\n", "\n  ")
	_, err := callDecrypt(nil, true, indented)
	if err == nil || !strings.Contains(err.Error(), "<<-EOT") || !strings.Contains(err.Error(), `"|"`) {
		t.Fatalf("err = %v, want a hint about YAML | and HCL <<-EOT", err)
	}
}

func TestDecrypt_DryRunRejectsCorruptHeader(t *testing.T) {
	// Losing a whole armor line inside the age header keeps the armor valid,
	// so only parsing the header catches it without a key.
	lines := strings.Split(encryptArmored(t, "s3cr3t", newX25519(t).Recipient()), "\n")
	corrupt := strings.Join(append(lines[:2:2], lines[3:]...), "\n")
	if _, err := callDecrypt(nil, true, corrupt); err == nil {
		t.Fatal("dry-run accepted a value with a corrupt age header")
	}
}
