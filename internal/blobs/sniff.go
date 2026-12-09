package blobs

import "bytes"

const (
	MimePDF  = "application/pdf"
	MimeJPEG = "image/jpeg"
	MimePNG  = "image/png"
	MimeGIF  = "image/gif"
	MimeWebP = "image/webp"
)

// AllowedMIMEs è ordinato come nel contratto API condiviso.
var AllowedMIMEs = []string{MimePDF, MimeJPEG, MimePNG, MimeWebP, MimeGIF}

// DetectMIME riconosce esclusivamente le firme ammesse dal contratto.
// Per il PDF la firma può comparire entro i primi 1024 byte.
func DetectMIME(head []byte) string {
	if len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff {
		return MimeJPEG
	}
	if len(head) >= 8 && bytes.Equal(head[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return MimePNG
	}
	if len(head) >= 6 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a") {
		return MimeGIF
	}
	if len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP" {
		return MimeWebP
	}
	limit := len(head)
	if limit > 1024 {
		limit = 1024
	}
	if limit >= 5 && bytes.Contains(head[:limit], []byte("%PDF-")) {
		return MimePDF
	}
	return ""
}

// KindForMIME converte un MIME ammesso nel tipo logico dell'allegato.
func KindForMIME(m string) string {
	switch m {
	case MimePDF:
		return "pdf"
	case MimeJPEG, MimePNG, MimeGIF, MimeWebP:
		return "image"
	default:
		return ""
	}
}

// IsAllowedMIME verifica l'allowlist del contratto.
func IsAllowedMIME(m string) bool {
	return KindForMIME(m) != ""
}
