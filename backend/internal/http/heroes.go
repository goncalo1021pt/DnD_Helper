package http

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

// ListMyCharacters returns the caller's heroes across all campaigns,
// including the unseated ones resting in My Heroes.
func (s *Server) ListMyCharacters(ctx context.Context, _ api.ListMyCharactersRequestObject) (api.ListMyCharactersResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.ListMyCharacters401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	me, err := s.queries.GetUserByID(ctx, uid)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.ListCharactersByOwner(ctx, uid)
	if err != nil {
		return nil, err
	}
	// One read for the whole shelf's classes (#190), as the roster does.
	classRows, err := s.queries.ListCharacterClassesForOwner(ctx, uid)
	if err != nil {
		return nil, err
	}
	classesOf := byCharacter(classesFromOwner(classRows))
	out := make([]api.Character, 0, len(rows))
	for _, row := range rows {
		// A token minted for one table reads the shelf and that table's
		// heroes; one seated elsewhere is not listed (#294).
		if row.CampaignID.Valid && !tableAllowed(ctx, uuid.UUID(row.CampaignID.Bytes)) {
			continue
		}
		c := toAPICharacterWithClass(db.Character{
			ID: row.ID, CampaignID: row.CampaignID, OwnerUserID: row.OwnerUserID,
			Name: row.Name, Class: row.Class, Level: row.Level,
			HpCurrent: row.HpCurrent, HpMax: row.HpMax, CreatedAt: row.CreatedAt,
			Strength: row.Strength, Dexterity: row.Dexterity, Constitution: row.Constitution,
			Intelligence: row.Intelligence, Wisdom: row.Wisdom, Charisma: row.Charisma,
			Skills: row.Skills, ClassID: row.ClassID, SpeciesID: row.SpeciesID,
			BackgroundID:   row.BackgroundID,
			SubclassID:     row.SubclassID,
			Feats:          row.Feats,
			SpeciesChoices: row.SpeciesChoices,
			ClassChoices:   row.ClassChoices,
			SpellSlotsUsed: row.SpellSlotsUsed,
			HitDiceSpent:   row.HitDiceSpent,
			PoolsUsed:      row.PoolsUsed,
			Xp:             row.Xp,
			PendingLevels:  row.PendingLevels,
			TableBorn:      row.TableBorn,
			Kind:           row.Kind,
			PregenBy:       row.PregenBy,
		}, me.Name, uid, row.ClassData, classesOf[row.ID])
		c.CampaignName = row.CampaignName
		out = append(out, c)
	}
	return api.ListMyCharacters200JSONResponse(out), nil
}

// CreateMyCharacter forges a hero in My Heroes, seated nowhere yet.
func (s *Server) CreateMyCharacter(ctx context.Context, request api.CreateMyCharacterRequestObject) (api.CreateMyCharacterResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.CreateMyCharacter401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	in, errMsg := validateCharacterInput(request.Body)
	if errMsg != "" {
		return api.CreateMyCharacter400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: errMsg}}, nil
	}
	character, err := s.queries.CreateAccountCharacter(ctx, db.CreateAccountCharacterParams{
		OwnerUserID: uid,
		Name:        in.name,
		Class:       in.class,
		Level:       in.level,
		HpCurrent:   in.hpCurrent,
		HpMax:       in.hpMax,
	})
	if err != nil {
		return nil, err
	}
	me, err := s.queries.GetUserByID(ctx, uid)
	if err != nil {
		return nil, err
	}
	return api.CreateMyCharacter201JSONResponse(toAPICharacter(character, me.Name, uid)), nil
}

// SeatCharacter moves a hero to a campaign table, or back to My Heroes.
// Seating is the owner's act alone; unseating is the owner's — or the seated
// table's DM benching the hero back to the owner's shelf (#179).
func (s *Server) SeatCharacter(ctx context.Context, request api.SeatCharacterRequestObject) (api.SeatCharacterResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.SeatCharacter401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	character, err := s.queries.GetCharacter(ctx, uuid.UUID(request.CharacterId))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return api.SeatCharacter404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return nil, err
	}
	if character.OwnerUserID != uid {
		prevCampaign, wasSeated := seatedCampaign(character)
		unseating := request.Body == nil || request.Body.CampaignId == nil
		if !wasSeated || !unseating {
			return api.SeatCharacter403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		}
		if _, err := s.requireDM(ctx, prevCampaign); err != nil {
			switch {
			case errors.Is(err, errNoAuth):
				return api.SeatCharacter401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
			case errors.Is(err, errForbidden):
				return api.SeatCharacter403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
			default:
				return nil, err
			}
		}
	}
	if character.TableBorn {
		return api.SeatCharacter400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
			Error: "this character was born at the table and cannot leave it",
		}}, nil
	}
	// A sheet forged for one of the Folk is a body, not a hero (#227): it holds
	// no seat to give up, and unseating it would strand it at no campaign at
	// all, where nothing lists it.
	if character.Kind == db.CharacterKindNpc {
		return api.SeatCharacter400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
			Error: "this sheet belongs to one of the Folk, not to a seat at the table",
		}}, nil
	}

	var target pgtype.UUID
	var campaignName *string
	if request.Body != nil && request.Body.CampaignId != nil {
		campaignID := uuid.UUID(*request.Body.CampaignId)
		campaign, err := s.queries.GetCampaign(ctx, campaignID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return api.SeatCharacter404JSONResponse{NotFoundJSONResponse: notFound()}, nil
			}
			return nil, err
		}
		membership, err := s.queries.GetMembership(ctx, db.GetMembershipParams{UserID: uid, CampaignID: campaignID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return api.SeatCharacter403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
			}
			return nil, err
		}
		// The table seats a bounded number of heroes per player (#171).
		seated, err := s.queries.CountSeatedByOwner(ctx, db.CountSeatedByOwnerParams{
			OwnerUserID: character.OwnerUserID, CampaignID: pgUUID(campaignID), ID: character.ID,
		})
		if err != nil {
			return nil, err
		}
		if seated >= int64(campaign.MaxSeatedPerPlayer) {
			return api.SeatCharacter400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
				Error: seatCapMessage(campaign.MaxSeatedPerPlayer),
			}}, nil
		}
		// Strict seating: every rules reference must be legal in this world.
		refs, err := s.sheetContentIDs(ctx, character)
		if err != nil {
			return nil, err
		}
		blockers, err := s.codexGate(ctx, campaignID, refs, character.Name)
		if err != nil {
			return nil, err
		}
		if len(blockers) > 0 {
			conflict := api.SeatConflict{Error: "the codex has not admitted this hero's lineage"}
			for _, b := range blockers {
				conflict.Missing = append(conflict.Missing, seatConflictItem(b))
			}
			return api.SeatCharacter409JSONResponse(conflict), nil
		}
		// A barred door: players lodge a request and wait for the DM's nod.
		if campaign.RequireSeatingApproval && membership.Role != db.MembershipRoleDm {
			if err := s.queries.UpsertSeatRequest(ctx, db.UpsertSeatRequestParams{
				CharacterID: character.ID, CampaignID: campaignID,
			}); err != nil {
				return nil, err
			}
			s.logEvent(ctx, campaignID, uid, "hero_seated",
				fmt.Sprintf("%s waits at the door for the DM's nod", character.Name))
			// The DM's open door page hears the knock without a refresh (#247).
			s.publish(campaignID, live.TopicParty)
			// And the DMs who are not looking hear it too (#315).
			userName, _ := s.ownerName(ctx, uid)
			aud, audErr := s.dmsAt(ctx, campaignID)
			s.emit(ctx, campaignID, events.SeatRequested, aud, audErr, api.SeatEventPayload{
				HeroId: openapi_types.UUID(character.ID), HeroName: character.Name,
				UserId: openapi_types.UUID(uid), UserName: userName,
			})
			return api.SeatCharacter202JSONResponse(api.SeatPending{
				CampaignId: campaignID, CampaignName: campaign.Name,
			}), nil
		}
		target = pgUUID(campaignID)
		campaignName = &campaign.Name
	}

	// Seating or unseating clears any request still waiting at a door —
	// unseating doubles as the player's way to withdraw one.
	if _, err := s.queries.DeleteSeatRequest(ctx, character.ID); err != nil {
		return nil, err
	}

	updated, err := s.queries.SeatCharacter(ctx, db.SeatCharacterParams{
		ID:         character.ID,
		CampaignID: target,
	})
	if err != nil {
		return nil, err
	}
	owner, err := s.queries.GetUserByID(ctx, updated.OwnerUserID)
	if err != nil {
		return nil, err
	}
	if target.Valid {
		s.logEvent(ctx, uuid.UUID(target.Bytes), uid, "hero_seated",
			fmt.Sprintf("%s takes a seat at the table", updated.Name))
		s.publish(uuid.UUID(target.Bytes), live.TopicParty)
	} else if prevCampaign, wasSeated := seatedCampaign(character); wasSeated {
		msg := fmt.Sprintf("%s leaves the table", updated.Name)
		if character.OwnerUserID != uid {
			msg = fmt.Sprintf("The DM benches %s — the hero returns to %s's shelf", updated.Name, owner.Name)
		}
		s.logEvent(ctx, prevCampaign, uid, "hero_unseated", msg)
		// A bench or a leave reaches the player's open menu live (#247).
		s.publish(prevCampaign, live.TopicParty)
	}
	out := toAPICharacterWithClass(updated, owner.Name, uid, s.classDataFor(ctx, updated), s.classesFor(ctx, updated))
	out.CampaignName = campaignName
	return api.SeatCharacter200JSONResponse(out), nil
}

// ListRules returns all content of one kind: the SRD seed plus this
// instance's homebrew. Any authenticated user may read the rules — except
// monsters, which belong to the Monster Den and stay behind the DM's screen.
// Players meet creatures through the Bestiary's measured reveal, not the raw
// library, so a non-DM sees an empty menagerie here.
func (s *Server) ListRules(ctx context.Context, request api.ListRulesRequestObject) (api.ListRulesResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.ListRules401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if request.Kind == api.ContentKindMonster {
		isDM, err := s.isDMAnywhere(ctx, uid)
		if err != nil {
			return nil, err
		}
		if !isDM {
			return api.ListRules200JSONResponse([]api.RulesContent{}), nil
		}
	}
	rows, err := s.queries.ListContentByKind(ctx, db.ListContentByKindParams{
		Kind:      db.ContentKind(string(request.Kind)),
		CreatedBy: pgUUID(uid),
	})
	if err != nil {
		return nil, err
	}
	// Collapse identical official-book content that several users each
	// imported: the same (name, book) shows once, preferring the viewer's own
	// copy. Content with no book (hand-made homebrew, SRD) never collapses, so
	// genuinely distinct entries that happen to share a name are all kept.
	type bookKey struct{ name, book string }
	seen := make(map[bookKey]int, len(rows))
	out := make([]api.RulesContent, 0, len(rows))
	for _, row := range rows {
		item := toAPIRulesContent(db.RulesContent{
			ID: row.ID, Kind: row.Kind, Source: row.Source,
			Name: row.Name, Summary: row.Summary, Data: row.Data,
			CreatedBy: row.CreatedBy,
		}, row.CreatorName, uid)

		book, _ := item.Data["book"].(string)
		if strings.TrimSpace(book) == "" {
			out = append(out, item)
			continue
		}
		key := bookKey{name: strings.ToLower(row.Name), book: book}
		if idx, ok := seen[key]; ok {
			// A copy of this official entry is already shown; keep the
			// viewer's own over anyone else's.
			if item.Mine && !out[idx].Mine {
				out[idx] = item
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, item)
	}
	return api.ListRules200JSONResponse(out), nil
}

// GetRulesContent returns one entry by id, under exactly the rule ListRules
// applies to the whole kind: anyone signed in may read what the list would
// show them, and a monster stays behind the DM's screen. It exists for the
// tracker's peek (#284) — a DM resting the pointer on a goblin mid-fight
// should read that goblin, not pull the whole Den to find it.
//
// Every refusal is the same 404. A 403 would tell a player that the id they
// hold names a monster the DM has not shown them, and a Den entry you may not
// read must not be tellable from one that never was.
func (s *Server) GetRulesContent(ctx context.Context, request api.GetRulesContentRequestObject) (api.GetRulesContentResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.GetRulesContent401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	refuse := api.GetRulesContent404JSONResponse{NotFoundJSONResponse: notFound()}

	row, err := s.queries.GetContent(ctx, uuid.UUID(request.ContentId))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse, nil
		}
		return nil, err
	}
	visible, err := s.queries.ContentVisibleTo(ctx, db.ContentVisibleToParams{ID: row.ID, CreatedBy: pgUUID(uid)})
	if err != nil {
		return nil, err
	}
	if visible && row.Kind == db.ContentKindMonster {
		if visible, err = s.isDMAnywhere(ctx, uid); err != nil {
			return nil, err
		}
	}
	if !visible {
		return refuse, nil
	}

	// The list carries the author's name beside homebrew; one entry should
	// read the same. An author who has since left leaves the stamp blank.
	var creator *string
	if row.CreatedBy.Valid {
		if name, err := s.ownerName(ctx, uuid.UUID(row.CreatedBy.Bytes)); err == nil {
			creator = &name
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	return api.GetRulesContent200JSONResponse(toAPIRulesContent(row, creator, uid)), nil
}
