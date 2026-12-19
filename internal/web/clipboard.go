package web

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"runtime"
	"unicode/utf16"
)

const maxClipboardBytes = 1 << 20 // 1 MiB

var errClipboardUnsupported = errors.New("native clipboard not supported on this OS")

// encodeUTF16LEWithBOM encodes a UTF-8 string into UTF-16LE bytes prefixed with a BOM (0xFF, 0xFE),
// suitable for Windows clip.exe so CJK/Unicode text preserves cleanly.
func encodeUTF16LEWithBOM(s string) []byte {
	runes := []rune(s)
	u16 := utf16.Encode(runes)
	buf := make([]byte, 2+len(u16)*2)
	buf[0] = 0xFF
	buf[1] = 0xFE
	for i, code := range u16 {
		binary.LittleEndian.PutUint16(buf[2+i*2:4+i*2], code)
	}
	return buf
}

func writeNativeClipboard(text string) error {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("pbcopy")
		cmd.Stdin = bytes.NewBufferString(text)
		return cmd.Run()
	case "windows":
		cmd := exec.Command("clip")
		cmd.Stdin = bytes.NewReader(encodeUTF16LEWithBOM(text))
		return cmd.Run()
	default:
		return errClipboardUnsupported
	}
}

func (s *Server) handleClipboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxClipboardBytes)
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := writeNativeClipboard(req.Text); err != nil {
		if errors.Is(err, errClipboardUnsupported) {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
