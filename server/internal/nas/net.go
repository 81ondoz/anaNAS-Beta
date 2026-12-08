// SPDX-License-Identifier: AGPL-3.0-only

package nas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
)

// NetKey is the system_kv entry of the confirmed NAS network model (module network). A
// change waiting for its confirmation is kept apart (network.candidate) and never reaches the shares.
const NetKey = "network.model"

// NetModel is the whole NAS network model, in the shape of the agent contract (net.apply).
type NetModel struct {
	Name         string       `json:"name"`
	Exclusive    bool         `json:"exclusive"`
	Multichannel bool         `json:"multichannel"`
	Bonds        []NetBond    `json:"bonds"`
	Networks     []NetNetwork `json:"networks"`
}

// NetBond bonds spare ports.
type NetBond struct {
	Name  string   `json:"name"`
	Mode  string   `json:"mode"`
	Ports []string `json:"ports"`
}

// NetNetwork is one NAS network.
type NetNetwork struct {
	ID          string `json:"id"`
	Device      string `json:"device"`
	VLAN        int    `json:"vlan"`
	Address     string `json:"address,omitempty"`
	DHCP        bool   `json:"dhcp"`
	Gateway     string `json:"gateway,omitempty"`
	MTU         int    `json:"mtu"`
	CheckTarget string `json:"check_target,omitempty"`
}

// Normal gives empty lists instead of null, as the agent contract wants.
func (m NetModel) Normal() NetModel {
	if m.Bonds == nil {
		m.Bonds = []NetBond{}
	}
	if m.Networks == nil {
		m.Networks = []NetNetwork{}
	}
	for i := range m.Bonds {
		if m.Bonds[i].Ports == nil {
			m.Bonds[i].Ports = []string{}
		}
	}
	return m
}

// Subnets returns the subnet of every network with a static address, by id; a DHCP network has none.
func (m NetModel) Subnets() map[string]string {
	out := map[string]string{}
	for _, n := range m.Networks {
		if p, err := netip.ParsePrefix(n.Address); err == nil && !n.DHCP {
			out[n.ID] = p.Masked().String()
		}
	}
	return out
}

// LoadNetModel reads the confirmed model; ok is false when none was ever confirmed.
func LoadNetModel(ctx context.Context, db *sql.DB) (m NetModel, ok bool, err error) {
	var raw string
	err = db.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, NetKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return NetModel{}.Normal(), false, nil
	}
	if err != nil {
		return m, false, err
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, false, fmt.Errorf("stored network model: %w", err)
	}
	return m.Normal(), true, nil
}

// NetParams returns the parameters of net.apply for the confirmed model (Re-apply sends them, the drift check
// adds check: true); ok is false when there is no model.
func NetParams(ctx context.Context, db *sql.DB) (map[string]any, bool, error) {
	m, ok, err := LoadNetModel(ctx, db)
	if err != nil || !ok {
		return nil, false, err
	}
	return map[string]any{"model": m}, true, nil
}

// ErrNetwork is a share or export limited to a network that is not a NAS network with a static address.
var ErrNetwork = errors.New("unknown network")

// CheckNetworks reports, as ErrNetwork, the first id that is not a static NAS network of the confirmed model.
func CheckNetworks(ctx context.Context, db *sql.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	m, _, err := LoadNetModel(ctx, db)
	if err != nil {
		return err
	}
	return checkIDs(m.Subnets(), ids)
}

func checkIDs(subnets map[string]string, ids []string) error {
	seen := map[string]bool{}
	for _, id := range ids {
		if subnets[id] == "" || seen[id] {
			return fmt.Errorf("%w: %q is not a NAS network with a static address, or is listed twice", ErrNetwork, id)
		}
		seen[id] = true
	}
	return nil
}

// NetworkUses lists the network ids the shares and exports are limited to, so a model change cannot drop one
// (or give it DHCP) and silently widen the access.
func NetworkUses(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	shares, err := Shares(ctx, db)
	if err != nil {
		return nil, err
	}
	exports, err := Exports(ctx, db)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, s := range shares {
		for _, id := range s.Networks {
			out[id] = append(out[id], "share "+s.Name)
		}
	}
	for _, e := range exports {
		for _, c := range e.Clients {
			if c.Network != "" {
				out[c.Network] = append(out[c.Network], "export "+e.Dataset)
			}
		}
	}
	return out, nil
}
