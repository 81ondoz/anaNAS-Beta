// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sort"
	"strings"
)

// section is one remote of an rclone configuration file: its keys in the order rclone writes them does not
// matter, so they are kept sorted.
type section map[string]string

// render writes the section as an rclone ini block. A value with a line break could open a second section, so
// it is refused (the callers validate earlier; this is the last line of defence).
func (s section) render(name string) ([]byte, error) {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("[" + name + "]\n")
	for _, k := range keys {
		v := s[k]
		if strings.ContainsAny(k+v, "\r\n\x00") || strings.ContainsAny(k, "=[] ") {
			return nil, errors.New("invalid configuration value")
		}
		b.WriteString(k + " = " + v + "\n")
	}
	return []byte(b.String()), nil
}

// parseSection reads the keys of [name] from an rclone configuration file; other sections are ignored.
func parseSection(data []byte, name string) (section, bool) {
	out, in, found := section{}, false, false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			in = line == "["+name+"]"
			found = found || in
		case in:
			if k, v, ok := strings.Cut(line, "="); ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return out, found
}

// rclone's "obscure" (fs/config/obscure in rclone v1.75.2): AES-CTR under a key published in its source. It is
// not encryption, only what rclone expects in password fields; the file itself is what is protected (0600).
var obscureKey = []byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d, 0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb, 0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

func ctr(iv []byte) cipher.Stream {
	block, _ := aes.NewCipher(obscureKey)
	return cipher.NewCTR(block, iv)
}

func obscure(plain string) string {
	out := make([]byte, aes.BlockSize+len(plain))
	_, _ = rand.Read(out[:aes.BlockSize])
	ctr(out[:aes.BlockSize]).XORKeyStream(out[aes.BlockSize:], []byte(plain))
	return base64.RawURLEncoding.EncodeToString(out)
}

func reveal(s string) (string, error) {
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(data) < aes.BlockSize {
		return "", errors.New("not an obscured value")
	}
	buf := data[aes.BlockSize:]
	ctr(data[:aes.BlockSize]).XORKeyStream(buf, buf)
	return string(buf), nil
}
