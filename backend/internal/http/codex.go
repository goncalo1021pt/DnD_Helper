package http

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/goncalo1021pt/questboard/backend/internal/api"
	"github.com/goncalo1021pt/questboard/backend/internal/auth"
	"github.com/goncalo1021pt/questboard/backend/internal/db"
	"github.com/goncalo1021pt/questboard/backend/internal/events"
	"github.com/goncalo1021pt/questboard/backend/internal/live"
)

/*
The codex is a campaign's world-truth for rules content:
  - SRD entries are legal by default; a DM may ban them (down to worlds with
    only custom classes).
  - Homebrew is invisible and illegal until a member who can see it asks and
    the DM enables it (or the DM enables what they can see directly) — or, at
    an open table (#446), until a hero carries it in.
*/

// codexBlocker describes one content entry keeping a hero out of a campaign.
// offerable: the person acting may send it to the DM — homebrew they can see
// that was never offered (#448).
type codexBlocker struct {
	row       db.RulesContent
	state     api.SeatConflictMissingState
	offerable bool
	// admissible: an open table may let it in on the actor's word — homebrew
	// they can see, not banned (#446).
	admissible bool
}

/*
codexRuling is the whole codex rule with the database taken out of it: given
what a piece of content IS and what the campaign has SAID about it, may a hero
carrying it sit down, and if not, what does the player get told.

The asymmetry is the rule. SRD is legal until a DM bans it — silence means yes.
Homebrew is illegal until a DM enables it — silence means no. So an unruled
entry goes opposite ways depending only on its source, which is the part worth
pinning down: get it backwards and a campaign either admits another author's
private homebrew or bars its own SRD.

`ruled` is separate from `status` because "no row in the codex" is a distinct
state from any ruling, and Go's zero value for CodexStatus is a real status.
Reading a missing row as its zero value is exactly the bug this signature makes
impossible to write.
*/
func codexRuling(source db.ContentSource, status db.CodexStatus, ruled bool) (bool, api.SeatConflictMissingState) {
	legal := (source == db.ContentSourceSrd && (!ruled || status != db.CodexStatusBanned)) ||
		(source == db.ContentSourceHomebrew && ruled && status == db.CodexStatusEnabled)
	if legal {
		return true, ""
	}
	switch {
	case ruled && status == db.CodexStatusBanned:
		return false, api.SeatConflictMissingStateBanned
	case ruled && status == db.CodexStatusProposed:
		return false, api.SeatConflictMissingStateProposed
	default:
		// Never offered to this table at all — the DM has nothing to act on yet.
		return false, api.SeatConflictMissingStateAbsent
	}
}

// sheetColumnIDs is the four rules references a hero carries on the character
// row itself: class, species, background, and a subclass once they have one.
// Split out of sheetContentIDs so the part that needs no database can be tested.
func sheetColumnIDs(c db.Character) []uuid.UUID {
	var ids []uuid.UUID
	for _, u := range []pgtype.UUID{c.ClassID, c.SpeciesID, c.BackgroundID, c.SubclassID} {
		if u.Valid {
			ids = append(ids, uuid.UUID(u.Bytes))
		}
	}
	return ids
}

// codexBlockers returns the given content entries that are NOT legal in the
// campaign: banned SRD, or homebrew that isn't enabled. At an open table
// (#446) it first admits what it can — see codexGate.
func (s *Server) codexBlockers(ctx context.Context, campaignID uuid.UUID, contentIDs []uuid.UUID) ([]codexBlocker, error) {
	return s.codexGate(ctx, campaignID, contentIDs, "")
}

/*
codexGate is every door's one question to the codex, asked by the person
acting (#446): seating, a seat approval, a level-up, a spell, an item, a feat,
a gift. Every one of those already funnels here, which is the point — the open
codex is one change, not nine.

At an open table (campaigns.open_codex, the default) homebrew the actor can
see that is absent or merely proposed is admitted on the spot — the same entry,
a reference, never a copy — and the table is told: a chronicle line, a live
nudge, and codex.offered to the DMs. What stays a blocker is what the DM said
no to (banned) and what the actor could not have reached anyway. A closed
table admits nothing and answers exactly as before.

heroName, when known, names who carried it in.
*/
func (s *Server) codexGate(ctx context.Context, campaignID uuid.UUID, contentIDs []uuid.UUID, heroName string) ([]codexBlocker, error) {
	if len(contentIDs) == 0 {
		return nil, nil
	}
	statusRows, err := s.queries.GetCodexStatuses(ctx, db.GetCodexStatusesParams{
		CampaignID: campaignID,
		Column2:    contentIDs,
	})
	if err != nil {
		return nil, err
	}
	statuses := map[uuid.UUID]db.CodexStatus{}
	for _, r := range statusRows {
		statuses[r.ContentID] = r.Status
	}

	actor, signedIn := auth.UserID(ctx)
	var blockers []codexBlocker
	seen := map[uuid.UUID]bool{}
	for _, id := range contentIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := s.queries.GetContent(ctx, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue // dangling reference; nothing to rule on
			}
			return nil, err
		}
		status, ruled := statuses[id]
		legal, state := codexRuling(row.Source, status, ruled)
		if legal {
			continue
		}
		b := codexBlocker{row: row, state: state}
		if signedIn && row.Source == db.ContentSourceHomebrew && row.Kind != db.ContentKindMonster &&
			state != api.SeatConflictMissingStateBanned {
			visible, err := s.queries.ContentVisibleTo(ctx, db.ContentVisibleToParams{ID: row.ID, CreatedBy: pgUUID(actor)})
			if err != nil {
				return nil, err
			}
			b.offerable = visible && state == api.SeatConflictMissingStateAbsent
			b.admissible = visible
		}
		blockers = append(blockers, b)
	}
	return s.admitOpen(ctx, campaignID, blockers, heroName)
}

// admitOpen lets in what an open table admits on its own and returns what is
// left standing in the way.
func (s *Server) admitOpen(ctx context.Context, campaignID uuid.UUID, blockers []codexBlocker, heroName string) ([]codexBlocker, error) {
	var admit []codexBlocker
	for _, b := range blockers {
		if b.admissible {
			admit = append(admit, b)
		}
	}
	if len(admit) == 0 {
		return blockers, nil
	}
	campaign, err := s.queries.GetCampaign(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	if !campaign.OpenCodex {
		return blockers, nil
	}
	actor, _ := auth.UserID(ctx)
	ids := make([]uuid.UUID, 0, len(admit))
	for _, b := range admit {
		ids = append(ids, b.row.ID)
	}
	if err := s.queries.SetCodexStatusBulk(ctx, db.SetCodexStatusBulkParams{
		CampaignID: campaignID,
		Column2:    ids,
		Status:     db.CodexStatusEnabled,
		ProposedBy: pgUUID(actor),
	}); err != nil {
		return nil, err
	}
	s.announceCodex(ctx, campaignID, admit, heroName, true)

	var left []codexBlocker
	for _, b := range blockers {
		if !b.admissible {
			left = append(left, b)
		}
	}
	return left, nil
}

// announceCodex tells the table homebrew arrived: a chronicle line everyone
// reads, a nudge so House Rules and its badge follow, and codex.offered to the
// DMs — who are told because it is theirs to rule on, and the only ones,
// because a request is between a player and the screen.
func (s *Server) announceCodex(ctx context.Context, campaignID uuid.UUID, entries []codexBlocker, heroName string, admitted bool) {
	actor, _ := auth.UserID(ctx)
	who, _ := s.ownerName(ctx, actor)
	if who == "" {
		who = "Somebody"
	}
	names := make([]string, 0, len(entries))
	payload := api.CodexEventPayload{UserId: openapi_types.UUID(actor), UserName: who, Admitted: admitted}
	if heroName != "" {
		payload.HeroName = &heroName
	}
	for _, b := range entries {
		names = append(names, fmt.Sprintf("%q (%s)", b.row.Name, b.row.Kind))
		item := struct {
			AuthorName *string            `json:"authorName,omitempty"`
			Id         openapi_types.UUID `json:"id"`
			Kind       string             `json:"kind"`
			Name       string             `json:"name"`
		}{Id: openapi_types.UUID(b.row.ID), Kind: string(b.row.Kind), Name: b.row.Name}
		if b.row.CreatedBy.Valid {
			if author, err := s.ownerName(ctx, uuid.UUID(b.row.CreatedBy.Bytes)); err == nil && author != "" {
				item.AuthorName = &author
			}
		}
		payload.Entries = append(payload.Entries, item)
	}
	carrier := who
	if heroName != "" {
		carrier = heroName
	}
	if admitted {
		s.logEvent(ctx, campaignID, actor, "codex_enabled",
			fmt.Sprintf("%s brings %s to the table", carrier, joinNames(names)))
	} else {
		s.logEvent(ctx, campaignID, actor, "codex_proposed",
			fmt.Sprintf("%s offers %s to the codex", who, joinNames(names)))
	}
	s.publish(campaignID, live.TopicCodex)
	aud, audErr := s.dmsAt(ctx, campaignID)
	s.emit(ctx, campaignID, events.CodexOffered, aud, audErr, payload)
}


// seatConflictItem shapes a blocker for the seat 409 payload (the generated
// Missing element is an anonymous struct, so the type is spelled out here).
func seatConflictItem(b codexBlocker) struct {
	Id   openapi_types.UUID `json:"id"`
	Kind string             `json:"kind"`
	Name string             `json:"name"`

	Offerable bool `json:"offerable"`
	// State absent = never offered; proposed = awaiting the DM; banned = the DM said no.
	State api.SeatConflictMissingState `json:"state"`
} {
	return struct {
		Id        openapi_types.UUID `json:"id"`
		Kind      string             `json:"kind"`
		Name      string             `json:"name"`
		Offerable bool               `json:"offerable"`
		// State absent = never offered; proposed = awaiting the DM; banned = the DM said no.
		State api.SeatConflictMissingState `json:"state"`
	}{Id: b.row.ID, Kind: string(b.row.Kind), Name: b.row.Name, Offerable: b.offerable, State: b.state}
}

// sheetContentIDs collects every rules reference a hero carries: the four
// sheet columns plus spell picks and content-backed inventory rows.
func (s *Server) sheetContentIDs(ctx context.Context, c db.Character) ([]uuid.UUID, error) {
	ids := sheetColumnIDs(c)
	refs, err := s.queries.ListCharacterContentRefs(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return append(ids, refs...), nil
}

// GetCodex lists every explicit ruling and proposal for a campaign (members).
func (s *Server) GetCodex(ctx context.Context, request api.GetCodexRequestObject) (api.GetCodexResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	if _, err := s.requireMember(ctx, campaignID); err != nil {
		switch {
		case errors.Is(err, errNoAuth):
			return api.GetCodex401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.GetCodex403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		default:
			return nil, err
		}
	}
	uid, _ := auth.UserID(ctx)
	rows, err := s.queries.ListCodex(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	out := make([]api.CodexEntry, 0, len(rows))
	for _, row := range rows {
		content := toAPIRulesContent(db.RulesContent{
			ID: row.ContentID, Kind: row.Kind, Source: row.Source,
			Name: row.Name, Summary: row.Summary, Data: row.Data,
			CreatedBy: row.CreatedBy,
		}, row.AuthorName, uid)
		out = append(out, api.CodexEntry{
			Content:      content,
			Status:       api.CodexEntryStatus(string(row.Status)),
			ProposerName: row.ProposerName,
		})
	}
	return api.GetCodex200JSONResponse(out), nil
}

// ProposeCodexContent lets a member ask the DM to admit homebrew. Any entry
// the member can already see may be asked for, not only their own (#446):
// what another table admitted is one request away from this one. Everything
// that can be sent is sent; a 400 only when none of it could be (#448).
func (s *Server) ProposeCodexContent(ctx context.Context, request api.ProposeCodexContentRequestObject) (api.ProposeCodexContentResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	member, err := s.requireMember(ctx, campaignID)
	if err != nil {
		switch {
		case errors.Is(err, errNoAuth):
			return api.ProposeCodexContent401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.ProposeCodexContent403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		default:
			return nil, err
		}
	}
	badRequest := func(msg string) (api.ProposeCodexContentResponseObject, error) {
		return api.ProposeCodexContent400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: msg}}, nil
	}
	if request.Body == nil || len(request.Body.ContentIds) == 0 {
		return badRequest("nothing to propose")
	}
	var sent []codexBlocker
	var refused []string
	seen := map[uuid.UUID]bool{}
	for _, id := range request.Body.ContentIds {
		if seen[uuid.UUID(id)] {
			continue
		}
		seen[uuid.UUID(id)] = true
		row, err := s.queries.GetContent(ctx, uuid.UUID(id))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				refused = append(refused, "an unknown entry")
				continue
			}
			return nil, err
		}
		if row.Source != db.ContentSourceHomebrew {
			refused = append(refused, row.Name+" is SRD and needs no request")
			continue
		}
		if row.Kind == db.ContentKindMonster {
			refused = append(refused, row.Name+" is a monster — those live in the Den")
			continue
		}
		visible, err := s.queries.ContentVisibleTo(ctx, db.ContentVisibleToParams{ID: row.ID, CreatedBy: pgUUID(member.UserID)})
		if err != nil {
			return nil, err
		}
		if !visible {
			// Indistinguishable from an id that names nothing: a request is
			// no way to learn what homebrew exists elsewhere.
			refused = append(refused, "an unknown entry")
			continue
		}
		if err := s.queries.ProposeCodexContent(ctx, db.ProposeCodexContentParams{
			CampaignID: campaignID,
			ContentID:  row.ID,
			ProposedBy: pgUUID(member.UserID),
		}); err != nil {
			return nil, err
		}
		sent = append(sent, codexBlocker{row: row})
	}
	if len(sent) == 0 {
		return badRequest("nothing could be sent: " + joinNames(refused))
	}
	s.announceCodex(ctx, campaignID, sent, "", false)
	return api.ProposeCodexContent204Response{}, nil
}

// mayRuleOn is the reach of a DM's verdict: SRD, homebrew the DM can see
// (their own, or admitted at a table they sit at — #446), or anything already
// offered to this campaign. A stranger's private homebrew stays out of reach.
func (s *Server) mayRuleOn(ctx context.Context, campaignID, dm uuid.UUID, row db.RulesContent) (bool, error) {
	if row.Source != db.ContentSourceHomebrew {
		return true, nil
	}
	visible, err := s.queries.ContentVisibleTo(ctx, db.ContentVisibleToParams{ID: row.ID, CreatedBy: pgUUID(dm)})
	if err != nil || visible {
		return visible, err
	}
	statuses, err := s.queries.GetCodexStatuses(ctx, db.GetCodexStatusesParams{
		CampaignID: campaignID,
		Column2:    []uuid.UUID{row.ID},
	})
	if err != nil {
		return false, err
	}
	return len(statuses) > 0, nil
}

// SetCodexStatus is the DM's verdict: enable homebrew, ban or unban anything.
func (s *Server) SetCodexStatus(ctx context.Context, request api.SetCodexStatusRequestObject) (api.SetCodexStatusResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	member, err := s.requireDM(ctx, campaignID)
	if err != nil {
		switch {
		case errors.Is(err, errNoAuth):
			return api.SetCodexStatus401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.SetCodexStatus403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		default:
			return nil, err
		}
	}
	badRequest := func(msg string) (api.SetCodexStatusResponseObject, error) {
		return api.SetCodexStatus400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: msg}}, nil
	}
	if request.Body == nil {
		return badRequest("a verdict body is required")
	}
	row, err := s.queries.GetContent(ctx, request.ContentId)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return api.SetCodexStatus404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return nil, err
	}

	// Monsters never enter a codex: they are DM-side reference, not player
	// options, and a codex row would leak them into player visibility.
	if row.Kind == db.ContentKindMonster {
		return badRequest("monsters live in the Den, not the codex")
	}

	// A DM may rule on SRD, homebrew they can see, or anything already
	// offered to this campaign — but cannot conjure a stranger's private homebrew.
	if ok, err := s.mayRuleOn(ctx, campaignID, member.UserID, row); err != nil {
		return nil, err
	} else if !ok {
		return badRequest(row.Name + " has not been offered to this table")
	}

	if err := s.queries.SetCodexStatus(ctx, db.SetCodexStatusParams{
		CampaignID: campaignID,
		ContentID:  row.ID,
		Status:     db.CodexStatus(string(request.Body.Status)),
		ProposedBy: pgUUID(member.UserID),
	}); err != nil {
		return nil, err
	}
	verdict := "admits %q (%s) into the world"
	if request.Body.Status == api.SetCodexStatusJSONBodyStatus("banned") {
		verdict = "bans %q (%s) from the world"
	}
	s.logEvent(ctx, campaignID, member.UserID, "codex_"+string(request.Body.Status),
		fmt.Sprintf("The DM "+verdict, row.Name, row.Kind))
	s.publish(campaignID, live.TopicCodex)
	return api.SetCodexStatus204Response{}, nil
}

// ClearCodexStatus removes a ruling: SRD returns to legal, homebrew to unseen.
func (s *Server) ClearCodexStatus(ctx context.Context, request api.ClearCodexStatusRequestObject) (api.ClearCodexStatusResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	if _, err := s.requireDM(ctx, campaignID); err != nil {
		switch {
		case errors.Is(err, errNoAuth):
			return api.ClearCodexStatus401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.ClearCodexStatus403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		default:
			return nil, err
		}
	}
	if err := s.queries.DeleteCodexEntry(ctx, db.DeleteCodexEntryParams{
		CampaignID: campaignID,
		ContentID:  request.ContentId,
	}); err != nil {
		return nil, err
	}
	s.publish(campaignID, live.TopicCodex)
	return api.ClearCodexStatus204Response{}, nil
}
