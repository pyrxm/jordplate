package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// encryptedPlaceholder is what decrypt() returns under --dry-run.
const encryptedPlaceholder = "ENCRYPTED"

// errNotArmored is deliberately fixed: age's armor errors quote the input's
// first line, which would leak a plaintext secret pasted by mistake.
var errNotArmored = errors.New(`decrypt: value is not ASCII-armored age data: encrypt with "age -a" and keep its lines exactly as written, unindented (a YAML "|" block or an HCL "<<-EOT" heredoc); it must start with ` + armor.Header)

// decrypt(ciphertext) -> plaintext of an ASCII-armored age value, decrypted
// with ids. In dry-run it only checks the format and returns
// encryptedPlaceholder, so no key is needed and no plaintext exists.
func decryptFunc(ids []age.Identity, dryRun bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "ciphertext", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			payload, err := io.ReadAll(armor.NewReader(strings.NewReader(args[0].AsString())))
			if err != nil || !bytes.HasPrefix(payload, []byte("age-encryption.org/v1\n")) {
				return cty.NilVal, errNotArmored
			}
			// The input is now known to be ciphertext (public, in git), and its
			// first armor line is unique per encryption: quote it so a failure
			// among many values says which one.
			first := strings.TrimSpace(strings.SplitN(strings.TrimSpace(args[0].AsString()), "\n", 3)[1])
			if dryRun {
				// The header parses without a key, so a damaged paste fails in a
				// key-less preview; damage to the encrypted body still needs one.
				if _, err := age.ExtractHeader(bytes.NewReader(payload)); err != nil {
					return cty.NilVal, fmt.Errorf("decrypt: value with first armor line %q: %w", first, err)
				}
				return cty.StringVal(encryptedPlaceholder), nil
			}
			if len(ids) == 0 {
				return cty.NilVal, errors.New("decrypt() has no key; pass --age-identity or --age-passphrase-file")
			}
			r, err := age.Decrypt(bytes.NewReader(payload), ids...)
			if err != nil {
				return cty.NilVal, fmt.Errorf("decrypt: value with first armor line %q: %w", first, err)
			}
			plain, err := io.ReadAll(r)
			if err != nil {
				return cty.NilVal, fmt.Errorf("decrypt: value with first armor line %q: %w", first, err)
			}
			if !utf8.Valid(plain) {
				return cty.NilVal, errors.New("decrypt: plaintext is not valid UTF-8; base64-encode binary secrets before encrypting")
			}
			return cty.StringVal(string(plain)), nil
		},
	})
}
