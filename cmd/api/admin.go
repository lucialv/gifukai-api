package api

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gofrs/uuid"
	"github.com/lucialv/gifukai-api/cmd/api/handlers"
	"github.com/lucialv/gifukai-api/pkg/gifmeta"
	"github.com/lucialv/gifukai-api/pkg/logging"
	"github.com/lucialv/gifukai-api/pkg/store"
	u "github.com/lucialv/gifukai-api/pkg/utils"
)

type adminGifItem struct {
	ID            int64    `json:"id"`
	Action        string   `json:"action"`
	Actions       []string `json:"actions"`
	Variant       *string  `json:"type,omitempty"`
	Pairing       string   `json:"pairing"`
	Bidirectional bool     `json:"bidirectional"`
	URL           string   `json:"url"`
	Filename      string   `json:"filename"`
	ContentType   string   `json:"content_type"`
	SizeBytes     int64    `json:"size_bytes"`
	NSFW          bool     `json:"nsfw"`
	Tags          string   `json:"tags,omitempty"`
	AnimeID       *int64   `json:"anime_id,omitempty"`
	AnimeName     *string  `json:"anime,omitempty"`
}

func buildAdminGifItems(gifs []store.Gif, cdnBaseURL string) []adminGifItem {
	items := make([]adminGifItem, 0, len(gifs))
	for _, g := range gifs {
		item := adminGifItem{
			ID:            g.ID,
			Action:        g.Action,
			Actions:       store.GifActions(&g),
			Variant:       g.Variant,
			Pairing:       g.Pairing,
			Bidirectional: g.Bidirectional,
			AnimeName:     g.AnimeName,
			URL:           fmt.Sprintf("%s/%s", cdnBaseURL, g.R2Key),
			Filename:      filepath.Base(g.R2Key),
			ContentType:   g.ContentType,
			SizeBytes:     g.SizeBytes,
			NSFW:          g.NSFW,
			AnimeID:       g.AnimeID,
		}
		if g.Tags != nil {
			item.Tags = *g.Tags
		}
		items = append(items, item)
	}
	return items
}

func parseActions(values []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			a := handlers.NormalizeAction(part)
			if a == "" {
				continue
			}
			if _, ok := seen[a]; ok {
				continue
			}
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

// swaps each alias for its real action and hands back the type it locks, if any :3
func (s *APIServer) resolveActionAliases(actions []string) (resolved []string, aliasType, badRequest string, err error) {
	seen := make(map[string]struct{}, len(actions))
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		alias, err := s.Store.ResolveAlias(a)
		if err != nil {
			return nil, "", "", err
		}
		if alias != nil {
			a = alias.Action
			if alias.Variant != nil && *alias.Variant != "" {
				if aliasType != "" && aliasType != *alias.Variant {
					return nil, "", fmt.Sprintf("aliases need different types: %s and %s", aliasType, *alias.Variant), nil
				}
				aliasType = *alias.Variant
			}
		}
		if _, ok := seen[a]; ok {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	return out, aliasType, "", nil
}

const maxUploadSize = 15 << 20 // 15 MB

func (s *APIServer) uploadGifHandler(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return nil
	}

	actions := parseActions(r.MultipartForm.Value["action"])
	if len(actions) == 0 {
		u.WriteError(w, http.StatusBadRequest, "at least one action is required")
		return nil
	}
	rawPrimary := actions[0]
	actions, aliasType, badRequest, err := s.resolveActionAliases(actions)
	if err != nil {
		return err
	}
	if badRequest != "" {
		u.WriteError(w, http.StatusBadRequest, badRequest)
		return nil
	}

	// first action drives type policy + R2 folder, the rest just tag along :3
	policy, badRequest, err := handlers.ResolveActionTypePolicy(s.Store, rawPrimary, r.FormValue("type"), false)
	if err != nil {
		return err
	}
	if badRequest != "" {
		u.WriteError(w, http.StatusBadRequest, badRequest)
		return nil
	}
	if aliasType != "" {
		policy.Type = aliasType
	}

	pairing := handlers.NormalizePairing(r.FormValue("pairing"))
	tags := r.FormValue("tags")
	nsfwStr := r.FormValue("nsfw")

	if msg := handlers.RequireTypeForTypedAction(policy); msg != "" {
		u.WriteError(w, http.StatusBadRequest, msg)
		return nil
	}
	if !handlers.ValidPairings[pairing] {
		u.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid pairing: %s (valid: f, m, ff, mm, fm, mf)", pairing))
		return nil
	}

	bidirectionalStr := r.FormValue("bidirectional")
	bidirectional := bidirectionalStr == "true" || bidirectionalStr == "1"
	if bidirectional && !handlers.IsDirectionalPairing(pairing) {
		u.WriteError(w, http.StatusBadRequest, "bidirectional is only allowed for mf or fm pairings")
		return nil
	}

	nsfw := nsfwStr == "true" || nsfwStr == "1"

	file, header, err := r.FormFile("file")
	if err != nil {
		u.WriteError(w, http.StatusBadRequest, "file is required: "+err.Error())
		return nil
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("failed to read uploaded file: %w", err)
	}

	// Sniff the real type from the bytes instead of trusting the (spoofable)
	// multipart header. A wrong content-type on R2 (e.g. application/octet-stream)
	// makes Discord's media proxy refuse the image, so reject anything that isn't
	// a genuine GIF and always store it as image/gif.
	if detected := http.DetectContentType(data); detected != "image/gif" {
		u.WriteError(w, http.StatusBadRequest, "only GIF files are accepted (got "+detected+")")
		return nil
	}
	contentType := "image/gif"

	id, err := uuid.NewV4()
	if err != nil {
		return fmt.Errorf("failed to generate UUID: %w", err)
	}
	ext := strings.ToLower(path.Ext(header.Filename))
	if ext == "" {
		ext = ".gif"
	}
	r2Key := fmt.Sprintf("%s/%s%s", policy.Action, id.String(), ext)

	data, err = gifmeta.Stamp(data, id.String())
	if err != nil {
		u.WriteError(w, http.StatusBadRequest, err.Error())
		return nil
	}

	if err := s.R2Storage.UploadFile(r2Key, data, contentType); err != nil {
		return fmt.Errorf("failed to upload to R2: %w", err)
	}

	gif := &store.Gif{
		Action:        policy.Action,
		Actions:       actions,
		Pairing:       pairing,
		Bidirectional: bidirectional,
		R2Key:         r2Key,
		ContentType:   contentType,
		SizeBytes:     int64(len(data)),
		NSFW:          nsfw,
		CreatedAt:     time.Now().UTC(),
	}
	if policy.Type != "" {
		gif.Variant = &policy.Type
	}
	if tags != "" {
		gif.Tags = &tags
	}
	if animeIDStr := r.FormValue("anime_id"); animeIDStr != "" {
		if aid, err := strconv.ParseInt(animeIDStr, 10, 64); err == nil {
			gif.AnimeID = &aid
		}
	}

	if err := s.Store.CreateGif(gif); err != nil {
		_ = s.R2Storage.DeleteFile(r2Key)
		return fmt.Errorf("failed to create gif record: %w", err)
	}
	resp := handlers.BuildGifResponse(gif, s.Config.CDNBaseURL)
	handlers.HideVariantIfUntyped(&resp, policy.HasTypes)

	logging.FromContext(r.Context()).Info("gif uploaded",
		slog.String("component", "gif"),
		slog.String("event", "gif_uploaded"),
		slog.Int64("gif_id", gif.ID),
		slog.String("action", policy.Action),
		slog.String("pairing", gif.Pairing),
		slog.Int64("size_bytes", gif.SizeBytes),
	)

	return u.WriteJSON(w, http.StatusCreated, resp)
}

func (s *APIServer) deleteGifHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	if err := s.R2Storage.DeleteFile(gif.R2Key); err != nil {
		return fmt.Errorf("failed to delete from R2: %w", err)
	}

	if err := s.Store.DeleteGif(gif.ID); err != nil {
		return fmt.Errorf("failed to delete gif record: %w", err)
	}

	logging.FromContext(r.Context()).Info("gif deleted",
		slog.String("component", "gif"),
		slog.String("event", "gif_deleted"),
		slog.Int64("gif_id", gif.ID),
		slog.String("r2_key", gif.R2Key),
	)

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *APIServer) listGifsHandler(w http.ResponseWriter, r *http.Request) error {
	policy, badRequest, err := handlers.ResolveActionTypePolicy(s.Store, r.URL.Query().Get("action"), r.URL.Query().Get("type"), false)
	if err != nil {
		return err
	}
	if badRequest != "" {
		u.WriteError(w, http.StatusBadRequest, badRequest)
		return nil
	}
	if policy.Action == "" {
		u.WriteError(w, http.StatusBadRequest, "action query param is required")
		return nil
	}

	pairing := handlers.NormalizePairing(r.URL.Query().Get("pairing"))
	limit, offset := handlers.ParsePagination(r, 50, 200)

	gifs, err := s.Store.GetGifsByActionAndPairing(policy.Action, pairing, policy.Type, limit, offset)
	if err != nil {
		return err
	}

	items := buildAdminGifItems(gifs, s.Config.CDNBaseURL)

	response := map[string]any{
		"action":    policy.Action,
		"has_types": policy.HasTypes,
		"gifs":      items,
		"count":     len(items),
	}
	if policy.Type != "" {
		response["type"] = policy.Type
	}

	return u.WriteJSON(w, http.StatusOK, response)
}

func (s *APIServer) listAllGifsHandler(w http.ResponseWriter, r *http.Request) error {
	pairing := handlers.NormalizePairing(r.URL.Query().Get("pairing"))
	limit, offset := handlers.ParsePagination(r, 50, 200)

	gifs, err := s.Store.ListAllGifs(pairing, limit, offset)
	if err != nil {
		return err
	}

	total, err := s.Store.CountAllGifs(pairing)
	if err != nil {
		return err
	}

	items := buildAdminGifItems(gifs, s.Config.CDNBaseURL)

	byPairing, err := s.Store.CountGifsByPairing("", "")
	if err != nil {
		return err
	}
	byPairing = u.OrEmpty(byPairing)

	return u.WriteJSON(w, http.StatusOK, map[string]any{
		"gifs":       items,
		"total":      total,
		"by_pairing": byPairing,
	})
}

func (s *APIServer) requireGif(w http.ResponseWriter, r *http.Request) (*store.Gif, error) {
	id, ok := handlers.ParseIDParam(w, r, "gifId", "gif ID")
	if !ok {
		return nil, nil
	}

	gif, err := s.Store.GetGifByID(id)
	if err != nil {
		return nil, err
	}
	if gif == nil {
		u.WriteError(w, http.StatusNotFound, "gif not found")
		return nil, nil
	}
	return gif, nil
}

func (s *APIServer) updateGifTagsHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		Tags string `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	var tagsPtr *string
	if body.Tags != "" {
		tagsPtr = &body.Tags
	}

	if err := s.Store.UpdateGifTags(gif.ID, tagsPtr); err != nil {
		return fmt.Errorf("failed to update tags: %w", err)
	}

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) updateGifPairingHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		Pairing string `json:"pairing"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	if !handlers.ValidPairings[body.Pairing] {
		u.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid pairing: %s (valid: f, m, ff, mm, fm, mf)", body.Pairing))
		return nil
	}

	if err := s.Store.UpdateGifPairing(gif.ID, body.Pairing); err != nil {
		return fmt.Errorf("failed to update pairing: %w", err)
	}

	// bidirectional only makes sense for mf/fm, so drop it otherwise ^^
	if gif.Bidirectional && !handlers.IsDirectionalPairing(body.Pairing) {
		if err := s.Store.UpdateGifBidirectional(gif.ID, false); err != nil {
			return fmt.Errorf("failed to reset bidirectional: %w", err)
		}
	}

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) updateGifActionsHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		Actions []string `json:"actions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	actions := parseActions(body.Actions)
	if len(actions) == 0 {
		u.WriteError(w, http.StatusBadRequest, "at least one action is required")
		return nil
	}
	actions, aliasType, badRequest, err := s.resolveActionAliases(actions)
	if err != nil {
		return err
	}
	if badRequest != "" {
		u.WriteError(w, http.StatusBadRequest, badRequest)
		return nil
	}

	if aliasType != "" && (gif.Variant == nil || *gif.Variant != aliasType) {
		if err := s.Store.UpdateGifVariant(gif.ID, &aliasType); err != nil {
			return fmt.Errorf("failed to update type: %w", err)
		}
	}

	if err := s.Store.SetGifActions(gif.ID, actions); err != nil {
		return fmt.Errorf("failed to update actions: %w", err)
	}

	return u.WriteJSON(w, http.StatusOK, map[string]any{"status": "updated", "actions": actions})
}

func (s *APIServer) updateGifBidirectionalHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		Bidirectional bool `json:"bidirectional"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	if body.Bidirectional && !handlers.IsDirectionalPairing(gif.Pairing) {
		u.WriteError(w, http.StatusBadRequest, "bidirectional is only allowed for mf or fm pairings")
		return nil
	}

	if err := s.Store.UpdateGifBidirectional(gif.ID, body.Bidirectional); err != nil {
		return fmt.Errorf("failed to update bidirectional: %w", err)
	}

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) updateGifTypeHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		Type *string `json:"type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	var variant *string
	if body.Type != nil {
		normalized, err := handlers.NormalizeGifType(*body.Type)
		if err != nil {
			u.WriteError(w, http.StatusBadRequest, err.Error())
			return nil
		}
		if normalized != "" {
			variant = &normalized
		}
	}

	hasTypes, err := s.Store.ActionHasTypes(gif.Action)
	if err != nil {
		return err
	}
	if msg := handlers.RequireVariantForTypedAction(gif.Action, hasTypes, variant); msg != "" {
		u.WriteError(w, http.StatusBadRequest, msg)
		return nil
	}

	if err := s.Store.UpdateGifVariant(gif.ID, variant); err != nil {
		return fmt.Errorf("failed to update type: %w", err)
	}

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) updateGifAnimeHandler(w http.ResponseWriter, r *http.Request) error {
	gif, err := s.requireGif(w, r)
	if gif == nil || err != nil {
		return err
	}

	var body struct {
		AnimeID *int64 `json:"anime_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}

	if err := s.Store.UpdateGifAnime(gif.ID, body.AnimeID); err != nil {
		return fmt.Errorf("failed to update anime: %w", err)
	}

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) listAnimesHandler(w http.ResponseWriter, r *http.Request) error {
	animes, err := s.Store.GetAllAnimes()
	if err != nil {
		return err
	}
	animes = u.OrEmpty(animes)
	return u.WriteJSON(w, http.StatusOK, animes)
}

func (s *APIServer) createAnimeHandler(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	if body.Name == "" {
		u.WriteError(w, http.StatusBadRequest, "name is required")
		return nil
	}

	anime := &store.Anime{Name: body.Name}
	if err := s.Store.CreateAnime(anime); err != nil {
		return fmt.Errorf("failed to create anime: %w", err)
	}

	logging.FromContext(r.Context()).Info("anime created",
		slog.String("component", "anime"),
		slog.String("event", "anime_created"),
		slog.Int64("anime_id", anime.ID),
		slog.String("name", anime.Name),
	)

	return u.WriteJSON(w, http.StatusCreated, anime)
}

func (s *APIServer) updateAnimeHandler(w http.ResponseWriter, r *http.Request) error {
	id, ok := handlers.ParseIDParam(w, r, "animeId", "anime ID")
	if !ok {
		return nil
	}

	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	if body.Name == "" {
		u.WriteError(w, http.StatusBadRequest, "name is required")
		return nil
	}

	if err := s.Store.UpdateAnime(id, body.Name); err != nil {
		return fmt.Errorf("failed to update anime: %w", err)
	}

	logging.FromContext(r.Context()).Info("anime updated",
		slog.String("component", "anime"),
		slog.String("event", "anime_updated"),
		slog.Int64("anime_id", id),
		slog.String("name", body.Name),
	)

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *APIServer) deleteAnimeHandler(w http.ResponseWriter, r *http.Request) error {
	id, ok := handlers.ParseIDParam(w, r, "animeId", "anime ID")
	if !ok {
		return nil
	}

	if err := s.Store.DeleteAnime(id); err != nil {
		return fmt.Errorf("failed to delete anime: %w", err)
	}

	logging.FromContext(r.Context()).Info("anime deleted",
		slog.String("component", "anime"),
		slog.String("event", "anime_deleted"),
		slog.Int64("anime_id", id),
	)

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *APIServer) listAliasesHandler(w http.ResponseWriter, r *http.Request) error {
	aliases, err := s.Store.GetAllAliases()
	if err != nil {
		return err
	}
	return u.WriteJSON(w, http.StatusOK, u.OrEmpty(aliases))
}

// validates the {alias, action, type} body and returns a ready ActionAlias :3
func (s *APIServer) parseAliasBody(w http.ResponseWriter, r *http.Request, alias string) (*store.ActionAlias, bool) {
	var body struct {
		Alias  string `json:"alias"`
		Action string `json:"action"`
		Type   string `json:"type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		u.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}

	if alias == "" {
		alias = handlers.NormalizeAction(body.Alias)
	}
	action := handlers.NormalizeAction(body.Action)

	if alias == "" {
		u.WriteError(w, http.StatusBadRequest, "alias is required")
		return nil, false
	}
	if action == "" {
		u.WriteError(w, http.StatusBadRequest, "action is required")
		return nil, false
	}
	if alias == action {
		u.WriteError(w, http.StatusBadRequest, "alias cannot equal its target action")
		return nil, false
	}

	actions, err := s.Store.GetAllActions()
	if err != nil {
		u.WriteError(w, http.StatusInternalServerError, "failed to load actions")
		return nil, false
	}
	if slices.Contains(actions, alias) {
		u.WriteError(w, http.StatusConflict, fmt.Sprintf("alias %s collides with an existing action", alias))
		return nil, false
	}

	variant, err := handlers.NormalizeGifType(body.Type)
	if err != nil {
		u.WriteError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	var variantPtr *string
	if variant != "" {
		variantPtr = &variant
	}

	return &store.ActionAlias{Alias: alias, Action: action, Variant: variantPtr}, true
}

func (s *APIServer) createAliasHandler(w http.ResponseWriter, r *http.Request) error {
	alias, ok := s.parseAliasBody(w, r, "")
	if !ok {
		return nil
	}

	if existing, err := s.Store.ResolveAlias(alias.Alias); err != nil {
		return err
	} else if existing != nil {
		u.WriteError(w, http.StatusConflict, fmt.Sprintf("alias %s already exists", alias.Alias))
		return nil
	}

	if err := s.Store.CreateAlias(alias); err != nil {
		return fmt.Errorf("failed to create alias: %w", err)
	}

	logging.FromContext(r.Context()).Info("alias created",
		slog.String("component", "alias"),
		slog.String("event", "alias_created"),
		slog.String("alias", alias.Alias),
		slog.String("action", alias.Action),
	)

	return u.WriteJSON(w, http.StatusCreated, alias)
}

func (s *APIServer) updateAliasHandler(w http.ResponseWriter, r *http.Request) error {
	name := handlers.NormalizeAction(chi.URLParam(r, "alias"))
	if name == "" {
		u.WriteError(w, http.StatusBadRequest, "alias is required")
		return nil
	}

	alias, ok := s.parseAliasBody(w, r, name)
	if !ok {
		return nil
	}

	if err := s.Store.UpdateAlias(alias.Alias, alias.Action, alias.Variant); err != nil {
		return fmt.Errorf("failed to update alias: %w", err)
	}

	logging.FromContext(r.Context()).Info("alias updated",
		slog.String("component", "alias"),
		slog.String("event", "alias_updated"),
		slog.String("alias", alias.Alias),
		slog.String("action", alias.Action),
	)

	return u.WriteJSON(w, http.StatusOK, alias)
}

func (s *APIServer) deleteAliasHandler(w http.ResponseWriter, r *http.Request) error {
	name := handlers.NormalizeAction(chi.URLParam(r, "alias"))
	if name == "" {
		u.WriteError(w, http.StatusBadRequest, "alias is required")
		return nil
	}

	if err := s.Store.DeleteAlias(name); err != nil {
		return fmt.Errorf("failed to delete alias: %w", err)
	}

	logging.FromContext(r.Context()).Info("alias deleted",
		slog.String("component", "alias"),
		slog.String("event", "alias_deleted"),
		slog.String("alias", name),
	)

	return u.WriteJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
