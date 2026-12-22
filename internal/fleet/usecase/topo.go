package usecase

import (
	"context"
	"errors"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
)

// TopoResult says what HandleTopo did, for the reply and the log.
type TopoResult struct {
	Known        bool   // the gateway is a bound controller; send status_reply
	AircraftSN   string // aircraft now linked to the gateway ("" = none)
	LinkChanged  bool
	NewAircraft  bool
	UnlinkedFrom string // controller the aircraft moved away from, if any
}

// HandleTopo applies an update_topo from gatewaySN. The MQTT ACL only lets a
// controller publish on its own sys/product/{sn}/status topic, so gatewaySN
// is authentic. Messages from unknown or rejected controllers are ignored
// (Known=false) and get no reply.
func (s *Service) HandleTopo(ctx context.Context, gatewaySN string, t domain.Topo) (TopoResult, error) {
	if !domain.SNPattern.MatchString(gatewaySN) {
		return TopoResult{}, nil
	}
	now := s.Now()
	var res TopoResult
	var discovered []domain.Device

	err := s.Store.InTx(ctx, func(st Store) error {
		rc, err := st.GetDevice(ctx, gatewaySN, true)
		if errors.Is(err, domain.ErrDeviceNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if rc.Kind != domain.KindRC || rc.Status == domain.StatusRejected {
			return nil
		}
		res.Known = true

		if int(t.Domain) == domain.DomainRC {
			rc.Domain, rc.Type, rc.SubType = int(t.Domain), int(t.Type), int(t.SubType)
		}
		touch(&rc, t.ThingVersion, now)
		if _, err := st.UpdateDevice(ctx, rc); err != nil {
			return err
		}

		// Pilot 2 has at most one aircraft; take the first valid one.
		var sub *domain.TopoSub
		for i := range t.SubDevices {
			d := &t.SubDevices[i]
			if int(d.Domain) == domain.DomainAircraft && domain.SNPattern.MatchString(d.SN) {
				sub = d
				break
			}
		}
		if sub != nil {
			ac, isNew, err := s.upsertAircraft(ctx, st, rc, *sub, now)
			if err != nil {
				return err
			}
			if ac.Kind != domain.KindAircraft {
				s.Log.Warn().Str("rc_sn", gatewaySN).Str("sn", sub.SN).Msg("fleet.topo.sn_is_rc")
				sub = nil
			} else {
				res.AircraftSN = ac.SN
				res.NewAircraft = isNew
				if isNew {
					discovered = append(discovered, ac)
				}
			}
		}
		return s.relink(ctx, st, gatewaySN, res.AircraftSN, now, &res)
	})
	if err != nil {
		return TopoResult{}, err
	}
	if !res.Known {
		s.Log.Warn().Str("gateway_sn", gatewaySN).Msg("fleet.topo.unknown_gateway")
		return res, nil
	}

	// Broker ACLs follow the link. They are not part of the transaction: a
	// failure is logged and fixed by the next update_topo, which Pilot 2
	// sends on every reconnect. A disconnect (no aircraft) keeps the
	// permission so the next power-on needs no broker change.
	if res.AircraftSN != "" {
		if err := s.MQTT.AllowAircraft(ctx, gatewaySN, res.AircraftSN); err != nil {
			s.Log.Error().Err(err).Str("rc_sn", gatewaySN).Msg("fleet.topo.acl_failed")
		}
	}
	if res.UnlinkedFrom != "" {
		if err := s.MQTT.RevokeAircraft(ctx, res.UnlinkedFrom, res.AircraftSN); err != nil {
			s.Log.Error().Err(err).Str("rc_sn", res.UnlinkedFrom).Msg("fleet.topo.acl_failed")
		}
	}
	for _, d := range discovered {
		s.record(ctx, audit.Entry{Action: audit.ActionDeviceDiscovered, Target: d.SN,
			Detail: map[string]any{"rc_sn": gatewaySN, "model": d.ModelKey(), "status": d.Status}})
	}
	return res, nil
}

func touch(d *domain.Device, thingVersion string, now time.Time) {
	if thingVersion != "" {
		v := thingVersion
		d.ThingVersion = &v
	}
	d.LastSeenAt = &now
	if d.ModelName == nil {
		if m := domain.LookupModel(d.Domain, d.Type, d.SubType); m.Known {
			name := m.Name
			d.ModelName = &name
		}
	}
}

// upsertAircraft adds a newly seen aircraft as pending (or active when the
// controller was paired with an auto-approve code) or refreshes a known one.
func (s *Service) upsertAircraft(ctx context.Context, st Store, rc domain.Device, sub domain.TopoSub, now time.Time) (domain.Device, bool, error) {
	d, err := st.GetDevice(ctx, sub.SN, true)
	switch {
	case errors.Is(err, domain.ErrDeviceNotFound):
		d = domain.Device{
			SN: sub.SN, WorkspaceID: rc.WorkspaceID, Kind: domain.KindAircraft,
			Domain: int(sub.Domain), Type: int(sub.Type), SubType: int(sub.SubType),
			Status: domain.StatusPending, Capability: domain.CapView,
		}
		touch(&d, sub.ThingVersion, now)
		e, err := st.LastEnrollmentForRC(ctx, rc.SN)
		if err != nil && !errors.Is(err, domain.ErrEnrollmentNotFound) {
			return domain.Device{}, false, err
		}
		if err == nil && e.AutoApprove && rc.Status == domain.StatusActive {
			approve(&d, e.CreatedBy, now)
		}
		d, err = st.InsertDevice(ctx, d)
		return d, true, err
	case err != nil:
		return domain.Device{}, false, err
	}
	if d.Kind != domain.KindAircraft {
		return d, false, nil
	}
	d.Domain, d.Type, d.SubType = int(sub.Domain), int(sub.Type), int(sub.SubType)
	// A model change can lower what the aircraft may do.
	d.Capability = d.Capability.AtMost(domain.LookupModel(d.Domain, d.Type, d.SubType).MaxCapability)
	touch(&d, sub.ThingVersion, now)
	d, err = st.UpdateDevice(ctx, d)
	return d, false, err
}

// relink makes gateway_link show rcSN ↔ aircraftSN as the open pair,
// closing whatever pairs conflict with it. History rows are never deleted.
func (s *Service) relink(ctx context.Context, st Store, rcSN, aircraftSN string, now time.Time, res *TopoResult) error {
	cur, err := st.ActiveLinkByRC(ctx, rcSN)
	if err != nil {
		return err
	}
	if cur != nil && cur.AircraftSN == aircraftSN {
		return nil
	}
	res.LinkChanged = true
	if cur != nil {
		if err := st.CloseLink(ctx, cur.ID, now); err != nil {
			return err
		}
	}
	if aircraftSN == "" {
		return nil
	}
	other, err := st.ActiveLinkByAircraft(ctx, aircraftSN)
	if err != nil {
		return err
	}
	if other != nil {
		if err := st.CloseLink(ctx, other.ID, now); err != nil {
			return err
		}
		res.UnlinkedFrom = other.RCSN
	}
	return st.OpenLink(ctx, rcSN, aircraftSN, now)
}
