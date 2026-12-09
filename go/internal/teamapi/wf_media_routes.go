package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Workflow media routes and concrete producers (lane wf_media):
// the twelve POST handlers behind WithWfMediaCapabilities
// (wf_media_caps.go), the fixed-catalog producer over
// WorkflowBuiltinMediaModels, and the keep-picture producer over
// *files.Store. Semantics mirror
// src/main/team-api/route-workflows.ts:386-427 and the Bun
// producers listed in wf_media_caps.go; every handler answers
// the Bun honest fallback while its seam is unwired (empty
// lists, null balances, {credits: null}) instead of failing —
// the announcement gate is what keeps those shapes unadvertised.

// Fixed keep-picture failure texts (Bun source texts
// error.workflow.pictureMissing / assetType in
// packages/i18n/src/messages/en/error/workflow.ts; the
// node-unsupported text is wfSatNodeUnsupportedText).
const (
	wfMediaPictureMissingText = "The picture is no longer on the server. Send it again."
	wfMediaAssetTypeText      = "Use a PNG, JPEG or WebP picture, an MP4 or MOV video, or an MP3, M4A, WAV, AAC, OGG or FLAC audio file."
	wfMediaPriceInvalidText   = "Invalid media price request."
)

// wfMediaAssetTypes is WORKFLOW_ASSET_TYPES (pictures + clips),
// the keepDraft type set workflows.ts passes to keepPicture.
var wfMediaAssetTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/webp": true,
	"video/mp4": true, "video/quicktime": true,
	"audio/mpeg": true, "audio/mp4": true, "audio/wav": true,
	"audio/aac": true, "audio/ogg": true, "audio/flac": true,
}

// wfMediaV1Aspects is WORKFLOW_MEDIA_CATALOG_V1_ASPECTS (the
// aspect filter Bun's catalogV1 applies).
var wfMediaV1Aspects = map[string]bool{
	"1:1": true, "4:3": true, "16:9": true,
	"9:16": true, "4:5": true, "5:4": true,
}

// wfMediaAllAspects is WORKFLOW_MEDIA_ASPECTS, the set the Bun
// price parser (isWorkflowMediaPriceRequest) accepts.
var wfMediaAllAspects = map[string]bool{
	"1:1": true, "4:3": true, "16:9": true, "9:16": true,
	"4:5": true, "5:4": true, "21:9": true, "3:4": true,
}

type wfMediaService struct {
	deps WfMediaDeps
}

// wfMediaEmptyModels is the honest-empty catalog answer.
func wfMediaEmptyModels() map[string]any {
	return map[string]any{"models": []WfMediaCatalogModel{}}
}

// wfMediaCatalog serves POST /v1/workflows/media/catalog:
// Bun's catalogV1 over the service catalog — openbot rows
// dropped (serviceCatalog), options/inputs/modes stripped,
// aspects filtered to the v1 set, models with no surviving
// aspect dropped, capped at WfMediaCatalogMax.
func (s *wfMediaService) wfMediaCatalog(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.Catalog == nil {
		return Result{Status: http.StatusOK, Body: wfMediaEmptyModels()}, nil
	}
	listed, err := s.deps.Catalog.WfMediaCatalog(ctx, "")
	if err != nil {
		return Result{}, err
	}
	models := make([]WfMediaCatalogModel, 0, len(listed))
	for _, model := range listed {
		if wire, ok := wfMediaV1Model(model); ok {
			models = append(models, wire)
		}
		if len(models) >= WfMediaCatalogMax {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": models}}, nil
}

// wfMediaPrice serves POST /v1/workflows/media/price. Without a
// catalog seam (or for a model it cannot quote) the answer is
// Bun's {credits: null}; a seam number outside the codec range
// is sanitized to null rather than emitted off-contract.
func (s *wfMediaService) wfMediaPrice(ctx context.Context, req Request) (Result, error) {
	priceReq, err := wfMediaDecodePrice(req.Body)
	if err != nil {
		return Result{}, err
	}
	var credits *float64
	if s.deps.Catalog != nil {
		quoted, err := s.deps.Catalog.WfMediaPrice(ctx, priceReq)
		if err != nil {
			return Result{}, err
		}
		if quoted != nil && !math.IsNaN(*quoted) && !math.IsInf(*quoted, 0) &&
			*quoted >= 0 && *quoted <= WfMediaPriceMax {
			value := *quoted
			credits = &value
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"credits": credits}}, nil
}

// wfMediaCreditCatalog serves POST /v1/workflows/media/credit/
// catalog: the openbot slice of the catalog (options/inputs
// kept, modes dropped — the v1 credit codec has no modes).
func (s *wfMediaService) wfMediaCreditCatalog(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.Credit == nil {
		return Result{Status: http.StatusOK, Body: wfMediaEmptyModels()}, nil
	}
	listed, _, err := s.deps.Credit.WfMediaCreditCatalog(ctx)
	if err != nil {
		return Result{}, err
	}
	models := make([]WfMediaCatalogModel, 0, len(listed))
	for _, model := range listed {
		models = append(models, wfMediaCreditModel(model))
		if len(models) >= WfMediaCatalogMax {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": models}}, nil
}

// wfMediaCreditUnavailable serves POST
// /v1/workflows/media/credit/unavailable.
func (s *wfMediaService) wfMediaCreditUnavailable(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	models := []WfMediaUnavailableModel{}
	if s.deps.Credit != nil {
		_, unavailable, err := s.deps.Credit.WfMediaCreditCatalog(ctx)
		if err != nil {
			return Result{}, err
		}
		for _, model := range unavailable {
			model.Kinds = wfMediaNonNilStrings(model.Kinds)
			models = append(models, model)
			if len(models) >= WfMediaCatalogMax {
				break
			}
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": models}}, nil
}

// wfMediaCreditCredits serves POST /v1/workflows/media/credit/
// credits: {openbot: balance | null}.
func (s *wfMediaService) wfMediaCreditCredits(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	var balance *WfMediaBalance
	if s.deps.Credit != nil {
		read, err := s.deps.Credit.WfMediaCreditBalance(ctx)
		if err != nil {
			return Result{}, err
		}
		balance = read
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"openbot": balance}}, nil
}

// wfMediaSunraProviders serves POST /v1/workflows/media/
// providers: {sunra: bool}.
func (s *wfMediaService) wfMediaSunraProviders(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	sunra := false
	if s.deps.Accounts != nil {
		sunra = s.deps.Accounts.WfMediaProviders().Sunra
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"sunra": sunra}}, nil
}

// wfMediaSunraCredits serves POST /v1/workflows/media/credits:
// {sunra: balance | null}.
func (s *wfMediaService) wfMediaSunraCredits(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	var balance *WfMediaBalance
	if s.deps.Accounts != nil {
		credits, err := s.deps.Accounts.WfMediaCredits(ctx, "sunra")
		if err != nil {
			return Result{}, err
		}
		balance = credits.Sunra
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"sunra": balance}}, nil
}

// wfMediaHiggsfieldProviders serves POST
// /v1/workflows/media/higgsfield/providers.
func (s *wfMediaService) wfMediaHiggsfieldProviders(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	higgsfield := false
	if s.deps.Accounts != nil {
		higgsfield = s.deps.Accounts.WfMediaProviders().Higgsfield
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"higgsfield": higgsfield}}, nil
}

// wfMediaHiggsfieldCredits serves POST
// /v1/workflows/media/higgsfield/credits.
func (s *wfMediaService) wfMediaHiggsfieldCredits(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	var balance *WfMediaBalance
	if s.deps.Accounts != nil {
		credits, err := s.deps.Accounts.WfMediaCredits(ctx, "higgsfield")
		if err != nil {
			return Result{}, err
		}
		balance = credits.Higgsfield
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"higgsfield": balance}}, nil
}

// wfMediaServiceAccounts serves POST
// /v1/workflows/media/service-accounts: {accounts} capped at
// WfMediaServiceAccountMax, empty while unwired.
func (s *wfMediaService) wfMediaServiceAccounts(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	accounts := []WfMediaServiceAccount{}
	if s.deps.Accounts != nil {
		for _, account := range s.deps.Accounts.WfMediaProviders().Accounts {
			accounts = append(accounts, account)
			if len(accounts) >= WfMediaServiceAccountMax {
				break
			}
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"accounts": accounts}}, nil
}

// wfMediaServiceCredits serves POST
// /v1/workflows/media/service-credits: {accounts} with balances.
func (s *wfMediaService) wfMediaServiceCredits(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	accounts := []WfMediaServiceAccountCredits{}
	if s.deps.Accounts != nil {
		credits, err := s.deps.Accounts.WfMediaCredits(ctx, "")
		if err != nil {
			return Result{}, err
		}
		for _, account := range credits.Accounts {
			accounts = append(accounts, account)
			if len(accounts) >= WfMediaServiceAccountMax {
				break
			}
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"accounts": accounts}}, nil
}

// wfMediaKeepPicture serves POST /v1/workflows/media/
// keep-picture {draftId} -> {fileId}. Without a keeper it
// answers Bun's node-unsupported refusal; the keeper's
// missing/type verdicts map onto the Bun refuse texts.
func (s *wfMediaService) wfMediaKeepPicture(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"draftId"}, nil)
	if err != nil {
		return Result{}, err
	}
	draftID, err := decodeWorkflowIdentifier(raw["draftId"], "draftId")
	if err != nil {
		return Result{}, err
	}
	if s.deps.Keeper == nil {
		return Result{}, errUnsupported(wfSatNodeUnsupportedText)
	}
	fileID, outcome, err := s.deps.Keeper.WfMediaKeepPicture(ctx, draftID)
	if err != nil {
		return Result{}, err
	}
	switch outcome {
	case WfMediaKept:
		if fileID == "" {
			return Result{}, errInvalid(wfMediaPictureMissingText)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"fileId": fileID}}, nil
	case WfMediaKeptMissing:
		return Result{}, errInvalid(wfMediaPictureMissingText)
	case WfMediaKeptType:
		return Result{}, errInvalid(wfMediaAssetTypeText)
	default:
		return Result{}, fmt.Errorf("wf_media: keeper outcome %q", outcome)
	}
}

// --- decoders ---------------------------------------------------------------

// wfMediaDecodePrice validates the price body per
// isWorkflowMediaPriceRequest (model identifier, kind, aspect
// from the full WORKFLOW_MEDIA_ASPECTS set, safe-count duration,
// nullable resolution of at most 16 UTF-16 units, boolean
// transparent, optional options of at most 16). Every failure
// answers the Bun parser's single text.
func wfMediaDecodePrice(body json.RawMessage) (WfMediaPriceRequest, error) {
	var out WfMediaPriceRequest
	bad := func() (WfMediaPriceRequest, error) {
		return out, errInvalid(wfMediaPriceInvalidText)
	}
	raw, err := decodeTurnBody(body,
		[]string{"model", "kind", "aspect", "duration", "resolution", "transparent"},
		[]string{"options"})
	if err != nil {
		return bad()
	}
	model, err := decodeWorkflowIdentifier(raw["model"], "model")
	if err != nil {
		return bad()
	}
	out.Model = model
	if err := json.Unmarshal(raw["kind"], &out.Kind); err != nil ||
		(out.Kind != WorkflowMediaKindImage && out.Kind != WorkflowMediaKindVideo) {
		return bad()
	}
	if err := json.Unmarshal(raw["aspect"], &out.Aspect); err != nil || !wfMediaAllAspects[out.Aspect] {
		return bad()
	}
	duration, err := decodeWorkflowCount(raw["duration"], "duration")
	if err != nil {
		return bad()
	}
	out.Duration = duration
	var resolution *string
	if err := json.Unmarshal(raw["resolution"], &resolution); err != nil {
		return bad()
	}
	if resolution != nil && utf16Len(*resolution) > 16 {
		return bad()
	}
	out.Resolution = resolution
	var transparent *bool
	if err := json.Unmarshal(raw["transparent"], &transparent); err != nil || transparent == nil {
		return bad()
	}
	out.Transparent = *transparent
	if encoded, present := raw["options"]; present {
		options, err := wfMediaDecodePriceOptions(encoded)
		if err != nil {
			return bad()
		}
		out.Options = options
	}
	return out, nil
}

// wfMediaDecodePriceOptions validates the optional price options
// list: at most 16 {name: identifier, value: string(64)} records.
func wfMediaDecodePriceOptions(encoded json.RawMessage) ([]WfMediaOptionValue, error) {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil || items == nil || len(items) > 16 {
		return nil, errInvalid(wfMediaPriceInvalidText)
	}
	options := make([]WfMediaOptionValue, 0, len(items))
	for _, item := range items {
		if len(item) != 2 {
			return nil, errInvalid(wfMediaPriceInvalidText)
		}
		nameRaw, hasName := item["name"]
		valueRaw, hasValue := item["value"]
		if !hasName || !hasValue {
			return nil, errInvalid(wfMediaPriceInvalidText)
		}
		name, err := decodeWorkflowIdentifier(nameRaw, "name")
		if err != nil {
			return nil, errInvalid(wfMediaPriceInvalidText)
		}
		var value string
		if err := json.Unmarshal(valueRaw, &value); err != nil || utf16Len(value) > 64 {
			return nil, errInvalid(wfMediaPriceInvalidText)
		}
		options = append(options, WfMediaOptionValue{Name: name, Value: value})
	}
	return options, nil
}

// --- wire shaping -----------------------------------------------------------

func wfMediaNonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func wfMediaNonNilDurations(in []int64) []int64 {
	if in == nil {
		return []int64{}
	}
	return in
}

// wfMediaV1Model projects one catalog row onto the v1 codec
// (Bun catalogV1): service providers only, no
// options/inputs/modes/defaultDuration, aspects filtered to the
// v1 set; ok=false when no aspect survives.
func wfMediaV1Model(model WfMediaCatalogModel) (WfMediaCatalogModel, bool) {
	if model.Provider != "sunra" && model.Provider != "higgsfield" {
		return WfMediaCatalogModel{}, false
	}
	aspects := make([]string, 0, len(model.Aspects))
	for _, aspect := range model.Aspects {
		if wfMediaV1Aspects[aspect] {
			aspects = append(aspects, aspect)
		}
	}
	if len(aspects) == 0 {
		return WfMediaCatalogModel{}, false
	}
	model.Aspects = aspects
	model.DefaultDuration = nil
	model.Options = nil
	model.Inputs = nil
	model.Modes = nil
	model.Kinds = wfMediaNonNilStrings(model.Kinds)
	model.Durations = wfMediaNonNilDurations(model.Durations)
	model.Resolutions = wfMediaNonNilStrings(model.Resolutions)
	return model, true
}

// wfMediaCreditModel projects one credit-catalog row onto the
// v1 credit codec: options/inputs kept, modes and
// defaultDuration dropped (the credit codec declares neither).
func wfMediaCreditModel(model WfMediaCatalogModel) WfMediaCatalogModel {
	model.DefaultDuration = nil
	model.Modes = nil
	model.Kinds = wfMediaNonNilStrings(model.Kinds)
	model.Aspects = wfMediaNonNilStrings(model.Aspects)
	model.Durations = wfMediaNonNilDurations(model.Durations)
	model.Resolutions = wfMediaNonNilStrings(model.Resolutions)
	return model
}

// --- concrete producers -----------------------------------------------------

// WfMediaBuiltinCatalogSource serves the fixed WORKFLOW_MEDIA_
// MODELS table (WorkflowBuiltinMediaModels — the same table the
// workflow runner resolves models against) as the service
// catalog, with workflowFixedCatalogModel shaping: first kind
// only, default aspects/durations/resolutions, transparent only
// for images. It never quotes a price (no sign-in to quote
// with): WfMediaPrice always answers (nil, nil), Bun's
// no-sign-in {credits: null} branch. See the divergence note in
// wf_media_caps.go before announcing workflows-media-catalog-v1
// with it.
type WfMediaBuiltinCatalogSource struct{}

// WfMediaCatalog implements WfMediaCatalogSource (only filters
// by provider when non-empty).
func (WfMediaBuiltinCatalogSource) WfMediaCatalog(_ context.Context, only string) ([]WfMediaCatalogModel, error) {
	models := []WfMediaCatalogModel{}
	for _, model := range WorkflowBuiltinMediaModels() {
		if model.Provider != "sunra" && model.Provider != "higgsfield" {
			continue
		}
		if only != "" && model.Provider != only {
			continue
		}
		kind := WorkflowMediaKindImage
		if len(model.Kinds) > 0 {
			kind = model.Kinds[0]
		}
		entry := model
		durations := []int64{}
		if kind == WorkflowMediaKindVideo {
			source := model.Durations
			if len(source) == 0 {
				source = workflowVideoDurationsDefault
			}
			for _, duration := range source {
				durations = append(durations, int64(duration))
			}
		}
		providerModel := model.ProviderModel
		if providerModel == "" {
			providerModel = model.ID
		}
		models = append(models, WfMediaCatalogModel{
			ID:            model.ID,
			Provider:      model.Provider,
			ProviderModel: providerModel,
			Name:          model.Name,
			Maker:         model.Maker,
			Kinds:         []string{kind},
			Aspects:       workflowMediaAspectsOf(kind, &entry),
			Durations:     durations,
			Resolutions:   workflowMediaResolutionsOf(kind, &entry),
			Transparent:   kind == WorkflowMediaKindImage && model.Transparent,
		})
	}
	return models, nil
}

// WfMediaPrice implements WfMediaCatalogSource: the builtin
// source holds no sign-in, so it never quotes.
func (WfMediaBuiltinCatalogSource) WfMediaPrice(_ context.Context, _ WfMediaPriceRequest) (*float64, error) {
	return nil, nil
}

// WfMediaDraftResolver is the draft read the keeper needs;
// *files.Store satisfies it.
type WfMediaDraftResolver interface {
	Resolve(id string) (files.Draft, error)
}

// WfMediaFilesKeeper is the keep-picture producer over a draft
// store (Bun mailbox.keepDraft): resolve the draft, gate its
// mime type on WORKFLOW_ASSET_TYPES, and return the kept id.
// Divergence: the Go files store serves a draft and its kept
// attachment as one record (see internal/files drafts), so the
// kept fileId is the draft id itself and the draft is not
// discarded — Bun copies to a fresh id and discards. A missing
// draft is the "missing" verdict; a sha mismatch (or any other
// store failure) is an error, mirroring Bun's stored-state
// failure.
type WfMediaFilesKeeper struct {
	Files WfMediaDraftResolver
}

// WfMediaKeepPicture implements WfMediaKeeper.
func (k WfMediaFilesKeeper) WfMediaKeepPicture(ctx context.Context, draftID string) (string, string, error) {
	if k.Files == nil {
		return "", WfMediaKeptMissing, nil
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	draft, err := k.Files.Resolve(draftID)
	if errors.Is(err, files.ErrAttachmentNotFound) {
		return "", WfMediaKeptMissing, nil
	}
	if err != nil {
		return "", "", err
	}
	if !wfMediaAssetTypes[draft.Mime] {
		return "", WfMediaKeptType, nil
	}
	return draftID, WfMediaKept, nil
}
