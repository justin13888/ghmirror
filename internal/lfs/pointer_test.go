package lfs

import (
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/state"
)

const testOID = "4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"

func TestParsePointer(t *testing.T) {
	const v1 = "version https://git-lfs.github.com/spec/v1\n"
	want := state.LFSObject{OID: testOID, Size: 12345}
	for name, content := range map[string]string{
		"plain":          v1 + "oid sha256:" + testOID + "\nsize 12345\n",
		"no newline":     v1 + "oid sha256:" + testOID + "\nsize 12345",
		"CRLF":           strings.ReplaceAll(v1+"oid sha256:"+testOID+"\nsize 12345\n", "\n", "\r\n"),
		"with extension": v1 + "ext-0-foo sha256:" + testOID + "\noid sha256:" + testOID + "\nsize 12345\n",
		"hawser":         "version https://hawser.github.com/spec/v1\noid sha256:" + testOID + "\nsize 12345\n",
		"git-media":      "version http://git-media.io/v/2\noid sha256:" + testOID + "\nsize 12345\n",
	} {
		if got, ok := ParsePointer([]byte(content)); !ok || got != want {
			t.Errorf("%s: %+v, %v", name, got, ok)
		}
	}
	for name, content := range map[string]string{
		"empty":           "",
		"text":            "hello\n",
		"version only":    v1,
		"another version": "version https://git-lfs.github.com/spec/v9\noid sha256:" + testOID + "\nsize 1\n",
		"no size":         v1 + "oid sha256:" + testOID + "\n",
		"no oid":          v1 + "size 1\n",
		"empty object":    v1 + "oid sha256:" + testOID + "\nsize 0\n",
		"negative size":   v1 + "oid sha256:" + testOID + "\nsize -1\n",
		"absurd size":     v1 + "oid sha256:" + testOID + "\nsize 9223372036854775807\n",
		"two sizes":       v1 + "oid sha256:" + testOID + "\nsize 1\nsize 2\n",
		"two oids":        v1 + "oid sha256:" + testOID + "\noid sha256:" + testOID + "\nsize 2\n",
		"another hash":    v1 + "oid md5:" + testOID + "\nsize 1\n",
		"short oid":       v1 + "oid sha256:" + testOID[1:] + "\nsize 1\n",
		"path as oid":     v1 + "oid sha256:../" + testOID[3:] + "\nsize 1\n",
		"upper-case oid":  v1 + "oid sha256:" + strings.ToUpper(testOID) + "\nsize 1\n",
		"prose":           v1 + "oid sha256:" + testOID + "\nsize 1\nprose\n",
		"too long":        v1 + "oid sha256:" + testOID + "\nsize 1\nx " + strings.Repeat("y", pointerLimit) + "\n",
	} {
		if got, ok := ParsePointer([]byte(content)); ok {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
}

func FuzzParsePointer(f *testing.F) {
	f.Add([]byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + testOID + "\nsize 12345\n"))
	f.Add([]byte("version http://git-media.io/v/2\r\nsize 1\r\n"))
	f.Fuzz(func(t *testing.T, content []byte) {
		o, ok := ParsePointer(content)
		if ok && (!ValidOID(o.OID) || o.Size <= 0 || o.Size > maxObjectSize) {
			t.Errorf("accepted %+v", o)
		}
	})
}
