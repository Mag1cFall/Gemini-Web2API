package browserchat

import (
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Keep only the tenant identifier. Never replay a chat URL, OAuth query,
// fragment or a destination supplied by the admin client.
const workspaceFile = "GeminiWorkspace"

var workspaceID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

func workspaceFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ""
	}
	origin, _ := targetOrigin(Enterprise)
	if u.Scheme+"://"+u.Host != origin {
		return ""
	}
	path := u.EscapedPath()
	if slot := accountRoute.FindString(path); slot != "" {
		path = "/" + strings.TrimPrefix(path, slot)
	}
	rest, ok := strings.CutPrefix(path, "/cid/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	if !workspaceID.MatchString(id) {
		return ""
	}
	return id
}

// This application-owned marker lives inside the worker's dedicated profile.
// Account removal cleans it with the profile. An existing binding never changes.
func readWorkspace(profile string) (string, error) {
	if !ValidProfile(profile) {
		return "", errors.New("invalid browser profile")
	}
	file := filepath.Join(profile, workspaceFile)
	info, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != 36 {
		return "", errors.New("invalid Gemini workspace marker")
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 37))
	if err != nil {
		return "", err
	}
	if !workspaceID.Match(b) {
		return "", errors.New("invalid Gemini workspace identifier")
	}
	return string(b), nil
}

func rememberWorkspace(profile, id string) error {
	if id == "" {
		return nil
	}
	if !workspaceID.MatchString(id) {
		return errors.New("invalid Gemini workspace identifier")
	}
	bound, err := readWorkspace(profile)
	if err != nil {
		return err
	}
	if bound != "" {
		if !strings.EqualFold(bound, id) {
			return errors.New("unexpected Gemini workspace")
		}
		return nil
	}
	file := filepath.Join(profile, workspaceFile)
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, id)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(file)
	}
	return err
}
