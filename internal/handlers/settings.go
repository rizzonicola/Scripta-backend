package handlers

import (
	"net/http"

	"notes-server/internal/db"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

type SettingsHandler struct {
	Settings *db.SettingsRepo
}

func NewSettingsHandler(settings *db.SettingsRepo) *SettingsHandler {
	return &SettingsHandler{Settings: settings}
}

// GetSettings gestisce GET /api/v1/user/settings.
// Restituisce le preferenze salvate dell'utente autenticato, oppure i valori
// di default se non ne ha mai salvate.
func (h *SettingsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, PUT")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}

	userID, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return
	}

	settings, err := h.Settings.Get(r.Context(), userID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura impostazioni")
		return
	}

	// Righe legacy con campi vuoti/zero/enum non più validi: normalizza ai
	// default invece di restituire un oggetto rotto al client.
	httpx.WriteJSON(w, http.StatusOK, normalizeSettings(settings))
}

// maxSettingsBodyBytes limita il body di PUT /api/v1/user/settings: è un
// oggetto piatto di pochi campi scalari, 16 KiB è già ordini di grandezza
// oltre il necessario.
const maxSettingsBodyBytes = 16 << 10 // 16 KiB

// UpdateSettings gestisce PUT /api/v1/user/settings.
// Il body deve contenere l'intero oggetto impostazioni (sostituzione completa,
// non merge parziale) — l'app client invia sempre lo stato corrente completo.
func (h *SettingsHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}

	userID, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return
	}

	// Puntatori per distinguere "campo assente" da "zero esplicito": un
	// oggetto incompleto non deve azzerare in silenzio le preferenze ai
	// default (PUT è sostituzione completa, il client manda tutto).
	var body struct {
		Theme       *string  `json:"theme"`
		ColorScheme *string  `json:"color_scheme"`
		Language    *string  `json:"language"`
		FontFamily  *string  `json:"font_family"`
		FontSize    *int     `json:"font_size"`
		LineSpacing *float64 `json:"line_spacing"`
		Layout      *string  `json:"layout"`
	}
	if !httpx.DecodeJSONBody(w, r, &body, maxSettingsBodyBytes) {
		return
	}
	if body.Theme == nil || body.ColorScheme == nil || body.Language == nil ||
		body.FontFamily == nil || body.FontSize == nil || body.LineSpacing == nil || body.Layout == nil {
		httpx.WriteError(w, http.StatusBadRequest, "oggetto impostazioni incompleto")
		return
	}
	incoming := models.UserSettings{
		Theme: *body.Theme, ColorScheme: *body.ColorScheme, Language: *body.Language,
		FontFamily: *body.FontFamily, FontSize: *body.FontSize,
		LineSpacing: *body.LineSpacing, Layout: *body.Layout,
	}
	if err := validateSettingsStrict(&incoming); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	saved, err := h.Settings.Upsert(r.Context(), userID, incoming)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore salvataggio impostazioni")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, saved)
}

var (
	validThemes = map[string]struct{}{
		"light": {}, "dark": {}, "system": {},
	}
	validColorSchemes = map[string]struct{}{
		"dark_teal": {}, "oled": {}, "nord": {}, "midnight_purple": {},
		"forest": {}, "coffee": {}, "clean_light": {}, "solarized_light": {},
	}
	validLanguages = map[string]struct{}{
		"it": {}, "en": {}, "fr": {}, "system": {},
	}
	validFontFamilies = map[string]struct{}{
		"Inter": {}, "JetBrains Mono": {},
	}
	validLayouts = map[string]struct{}{
		"single_pane": {}, "split": {}, "grid": {},
	}
)

// validateSettings applica controlli minimi e valori di fallback sicuri,
// evitando di persistere dati palesemente invalidi (es. font size negativo).
func validateSettings(s *models.UserSettings) error {
	defaults := models.DefaultUserSettings()

	if s.Theme == "" {
		s.Theme = defaults.Theme
	}
	if s.ColorScheme == "" {
		s.ColorScheme = defaults.ColorScheme
	}
	if s.Language == "" {
		s.Language = defaults.Language
	}
	if s.FontFamily == "" {
		s.FontFamily = defaults.FontFamily
	}
	if s.Layout == "" {
		s.Layout = defaults.Layout
	}
	if s.FontSize <= 0 {
		s.FontSize = defaults.FontSize
	}
	if s.FontSize < 8 || s.FontSize > 48 {
		return errInvalidField("font_size deve essere tra 8 e 48")
	}
	if s.LineSpacing <= 0 {
		s.LineSpacing = defaults.LineSpacing
	}
	if s.LineSpacing < 0.8 || s.LineSpacing > 3.0 {
		return errInvalidField("line_spacing deve essere tra 0.8 e 3.0")
	}
	if _, ok := validThemes[s.Theme]; !ok {
		return errInvalidField("theme non valido")
	}
	if _, ok := validColorSchemes[s.ColorScheme]; !ok {
		return errInvalidField("color_scheme non valido")
	}
	if _, ok := validLanguages[s.Language]; !ok {
		return errInvalidField("language non valido")
	}
	if _, ok := validFontFamilies[s.FontFamily]; !ok {
		return errInvalidField("font_family non valido")
	}
	if _, ok := validLayouts[s.Layout]; !ok {
		return errInvalidField("layout non valido")
	}
	return nil
}

type errInvalidField string

func (e errInvalidField) Error() string { return string(e) }

// validateSettingsStrict valida un oggetto completo senza riempire default:
// stringhe vuote e zeri espliciti sono fuori range come gli altri valori
// invalidi.
func validateSettingsStrict(s *models.UserSettings) error {
	if s.FontSize < 8 || s.FontSize > 48 {
		return errInvalidField("font_size deve essere tra 8 e 48")
	}
	if s.LineSpacing < 0.8 || s.LineSpacing > 3.0 {
		return errInvalidField("line_spacing deve essere tra 0.8 e 3.0")
	}
	if _, ok := validThemes[s.Theme]; !ok {
		return errInvalidField("theme non valido")
	}
	if _, ok := validColorSchemes[s.ColorScheme]; !ok {
		return errInvalidField("color_scheme non valido")
	}
	if _, ok := validLanguages[s.Language]; !ok {
		return errInvalidField("language non valido")
	}
	if _, ok := validFontFamilies[s.FontFamily]; !ok {
		return errInvalidField("font_family non valido")
	}
	if _, ok := validLayouts[s.Layout]; !ok {
		return errInvalidField("layout non valido")
	}
	return nil
}

// normalizeSettings ripara una riga salvata (legacy o corrotta) sostituendo
// con i default ogni campo vuoto, zero, fuori range o enum sconosciuto.
func normalizeSettings(s models.UserSettings) models.UserSettings {
	defaults := models.DefaultUserSettings()
	if _, ok := validThemes[s.Theme]; !ok {
		s.Theme = defaults.Theme
	}
	if _, ok := validColorSchemes[s.ColorScheme]; !ok {
		s.ColorScheme = defaults.ColorScheme
	}
	if _, ok := validLanguages[s.Language]; !ok {
		s.Language = defaults.Language
	}
	if _, ok := validFontFamilies[s.FontFamily]; !ok {
		s.FontFamily = defaults.FontFamily
	}
	if _, ok := validLayouts[s.Layout]; !ok {
		s.Layout = defaults.Layout
	}
	if s.FontSize < 8 || s.FontSize > 48 {
		s.FontSize = defaults.FontSize
	}
	if s.LineSpacing < 0.8 || s.LineSpacing > 3.0 {
		s.LineSpacing = defaults.LineSpacing
	}
	return s
}
