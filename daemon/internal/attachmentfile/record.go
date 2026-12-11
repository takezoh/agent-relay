package attachmentfile

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var ValidID = regexp.MustCompile("^tr_[a-f0-9]{32}$")

const metadata = ".relay-metadata"

type Record struct {
	Agent, Name, Token string
	Expires            time.Time
}

func Name(raw string) string {
	if !filepath.IsLocal(raw) || strings.ContainsAny(raw, "/\\:\x00") || raw == "." || strings.EqualFold(strings.TrimRight(raw, ". "), metadata) || strings.TrimRight(raw, ". ") != raw {
		return "attachment"
	}
	return raw
}
func Save(dir, id, agent, name string, created time.Time) error {
	if !ValidID.MatchString(id) {
		return errors.New("invalid attachment ID")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	record := Record{Agent: agent, Name: name, Token: hex.EncodeToString(secret[:]), Expires: created.Add(7 * 24 * time.Hour)}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "files", id, metadata)
	return os.WriteFile(path, raw, 0600)
}
func Load(dir, id string) (Record, bool) {
	var r Record
	if dir == "" || !ValidID.MatchString(id) {
		return r, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "files", id, metadata))
	if err != nil || json.Unmarshal(raw, &r) != nil || Name(r.Name) != r.Name || len(r.Token) != 64 || !r.Expires.After(time.Now()) {
		return Record{}, false
	}
	return r, true
}
