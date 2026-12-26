package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

const egressDDL = `CREATE TABLE IF NOT EXISTS station_egress_settings (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 station_id BIGINT NOT NULL,
 mode VARCHAR(16) NOT NULL,
 current_proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
 blocked BOOLEAN NOT NULL,
 config_version BIGINT NOT NULL,
 sequence_no BIGINT NOT NULL,
 due_at BIGINT NOT NULL,
 fingerprint VARCHAR(64) NOT NULL,
 snapshot LONGBLOB NOT NULL,
 PRIMARY KEY (node_id,station_id), KEY by_station(station_id),
 FOREIGN KEY (station_id) REFERENCES stations(id) ON DELETE CASCADE
) ENGINE=InnoDB`

type siteEgress struct {
	routeprobe.State
	StationID     int64  `json:"station_id"`
	StationName   string `json:"station_name"`
	Mode          string `json:"mode"`
	Version       int64  `json:"config_version"`
	Probing       bool   `json:"probing"`
	seq           int64
	fingerprint   string
	inputsChanged bool
}

func (s *store) readEgress(ctx context.Context, tx *sql.Tx, id int64, lock bool) (siteEgress, error) {
	e := siteEgress{StationID: id, Mode: "direct", State: routeprobe.State{Current: routeprobe.Direct, Routes: map[string]*routeprobe.Route{}}}
	query := `SELECT mode,config_version,sequence_no,fingerprint,snapshot,due_at<0 FROM station_egress_settings WHERE node_id=? AND station_id=?`
	if lock {
		query += " FOR UPDATE"
	}
	var data []byte
	err := tx.QueryRowContext(ctx, query, s.nodeID, id).Scan(&e.Mode, &e.Version, &e.seq, &e.fingerprint, &data, &e.inputsChanged)
	if errors.Is(err, sql.ErrNoRows) {
		return e, nil
	}
	if err != nil {
		return e, err
	}
	err = json.Unmarshal(data, &e.State)
	if e.Routes == nil {
		e.Routes = map[string]*routeprobe.Route{}
	}
	return e, err
}

func (s *store) writeEgress(ctx context.Context, tx *sql.Tx, e siteEgress) error {
	data, err := json.Marshal(e.State)
	if err != nil {
		return err
	}
	due := e.Next
	for _, r := range e.Routes {
		if r.Until > 0 && r.Until < due {
			due = r.Until
		}
	}
	// Progress/traffic writes must not consume a pending configuration change.
	if e.inputsChanged && e.Mode == "auto" {
		due = -1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO station_egress_settings(node_id,station_id,mode,current_proxy_node_id,blocked,config_version,sequence_no,due_at,fingerprint,snapshot)
 VALUES(?,?,?,NULLIF(?,'direct'),?,?,?,?,?,?) ON DUPLICATE KEY UPDATE mode=VALUES(mode),current_proxy_node_id=VALUES(current_proxy_node_id),blocked=VALUES(blocked),config_version=VALUES(config_version),sequence_no=VALUES(sequence_no),due_at=VALUES(due_at),fingerprint=VALUES(fingerprint),snapshot=VALUES(snapshot)`,
		s.nodeID, e.StationID, e.Mode, e.Current, e.Blocked, e.Version, e.seq, due, e.fingerprint, data)
	return err
}

type egressInput struct {
	StationID int64  `json:"station_id"`
	Mode      string `json:"mode"`
	ProxyID   string `json:"proxy_node_id"`
	Version   int64  `json:"config_version"`
}

func (s *store) configureEgress(in egressInput) error {
	if in.StationID <= 0 || (in.Mode == "fixed") != (in.ProxyID != "") {
		return validationError("请选择有效站点和出站方式。")
	}
	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var base string
		if err := tx.QueryRowContext(ctx, `SELECT base_url FROM stations WHERE id=? FOR UPDATE`, in.StationID).Scan(&base); err == sql.ErrNoRows {
			return validationError("指定站点不存在。")
		} else if err != nil {
			return err
		}
		e, err := s.readEgress(ctx, tx, in.StationID, true)
		if err != nil {
			return err
		}
		if in.Version != e.Version {
			return validationError("出站配置已更改，请刷新后重试。")
		}
		now, old := time.Now(), e.Current
		wasAuto := e.Mode == "auto"
		switch in.Mode {
		case "auto":
			u, err := url.Parse(base)
			if err != nil || !relaytransport.PublicURL(u) {
				return validationError("线路探测要求站点使用公开 HTTPS 地址。")
			}
			if e.Mode == "auto" {
				return nil
			}
		case "stop":
			if e.Mode != "auto" {
				return validationError("线路探测尚未开启。")
			}
			in.Mode = "direct"
			if e.Current != routeprobe.Direct {
				in.Mode = "fixed"
			}
		case "fixed":
			n, err := s.loadProxyNodeByID(ctx, tx, in.ProxyID)
			if err != nil || n.ID != in.ProxyID {
				return validationError("指定代理节点不存在或已不可用。")
			}
			e.Current = n.ID
			e.Routes[n.ID] = &routeprobe.Route{Name: n.Name}
		case "direct":
			e.Current = routeprobe.Direct
		default:
			return validationError("出站方式无效。")
		}
		if e.Mode == "auto" {
			e.Log(now, "配置取消 · 已停止线路探测")
		}
		if old != e.Current {
			e.Log(now, e.Name(old)+" → "+e.Name(e.Current)+" · 管理员指定")
		}
		e.State = routeprobe.State{Current: e.Current, Routes: map[string]*routeprobe.Route{}, History: e.History}
		if in.Mode == "fixed" {
			e.Routes[in.ProxyID] = &routeprobe.Route{}
		}
		e.Version++
		e.Mode = in.Mode
		if e.Mode != "auto" && wasAuto {
			e.Probe.Status = "cancelled"
			e.Probe.Phase = "已停止"
			e.Probe.UpdatedAt = now.UnixMilli()
			e.Probe.Reason = "管理员停用探测"
		}
		e.fingerprint = ""
		if e.Mode == "auto" {
			inputs, err := s.probeInputs(ctx, tx, e.StationID, false)
			if err != nil {
				return err
			}
			e.resetInputs(inputs, now)
			nowMS := now.UnixMilli()
			e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: "准备候选", StartedAt: nowMS, UpdatedAt: nowMS, Total: len(inputs.nodes)}
		}
		return s.writeEgress(ctx, tx, e)
	})
	if err == nil {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	return err
}

func (s *store) updateProbeProgress(station, version, seq int64, phase string, done, total int) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, station, true)
		if err != nil {
			return err
		}
		if e.Mode != "auto" || e.Version != version || e.seq != seq || e.Probe.Status != "running" {
			return nil
		}
		e.Probe.Phase, e.Probe.Done, e.Probe.Total = phase, done, total
		e.Probe.UpdatedAt = time.Now().UnixMilli()
		return s.writeEgress(ctx, tx, e)
	})
}

func (s *store) markProbeStatus(j *probeJob, status, reason string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, j.station, true)
		if err != nil {
			return err
		}
		if e.Mode != "auto" || e.Version != j.version || e.seq != j.seq {
			return nil
		}
		e.Probe.Status = status
		e.Probe.UpdatedAt = time.Now().UnixMilli()
		e.Probe.Reason = reason
		if status == "failed" {
			e.Probe.Error = reason
		}
		return s.writeEgress(ctx, tx, e)
	})
}

func (s *store) markInterruptedProbes() error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT station_id FROM station_egress_settings WHERE node_id=? AND mode='auto'`, s.nodeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var stations []int64
		for rows.Next() {
			var station int64
			if err := rows.Scan(&station); err != nil {
				return err
			}
			stations = append(stations, station)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, station := range stations {
			e, err := s.readEgress(ctx, tx, station, true)
			if err != nil {
				return err
			}
			if e.Probe.Status != "running" {
				continue
			}
			e.Probe.Status = "cancelled"
			e.Probe.Phase = "已中断"
			e.Probe.UpdatedAt = time.Now().UnixMilli()
			e.Probe.Reason = "服务重启导致任务中断"
			e.Next = 0
			if err := s.writeEgress(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

type egressSnapshot struct {
	node     *proxysub.Node
	id, name string
	version  int64
	auto     bool
}

func (s *store) siteEgressNode(ctx context.Context, tx *sql.Tx, station int64) (egressSnapshot, error) {
	var snap egressSnapshot
	var blocked bool
	err := tx.QueryRowContext(ctx, `SELECT e.mode='auto',e.config_version,e.blocked,COALESCE(e.current_proxy_node_id,''),COALESCE(n.name,'') FROM station_egress_settings e LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id WHERE e.node_id=? AND e.station_id=?`, s.nodeID, station).Scan(&snap.auto, &snap.version, &blocked, &snap.id, &snap.name)
	if err == sql.ErrNoRows {
		return snap, nil
	}
	if err != nil {
		return snap, err
	}
	if blocked {
		return snap, relaytransport.ErrNoRoute
	}
	if snap.id != "" {
		snap.node, err = s.loadProxyNodeByID(ctx, tx, snap.id)
		if snap.auto && errors.Is(err, relaytransport.ErrProxyUnavailable) {
			err = relaytransport.ErrNoRoute
		}
	}
	return snap, err
}
func (s egressSnapshot) mode() string {
	if s.id != "" {
		return "proxy"
	}
	return "direct"
}

type egressView struct {
	Sites []siteEgress    `json:"sites"`
	Nodes []proxyNodeView `json:"nodes"`
	Node  string          `json:"node"`
}

func (s *store) egressView() (egressView, error) {
	m, err := s.proxyManagement()
	if err != nil {
		return egressView{}, err
	}
	v := egressView{Sites: []siteEgress{}, Nodes: m.Nodes, Node: s.node + " · " + shortNodeID(s.nodeID)}
	names := map[string]string{routeprobe.Direct: "直连"}
	for _, n := range m.Nodes {
		if n.Available {
			names[n.ID] = n.Name
		}
	}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		for _, b := range m.Bindings {
			e, err := s.readEgress(ctx, tx, b.StationID, false)
			if err != nil {
				return err
			}
			e.Prune(time.Now())
			e.StationName = b.StationName
			if _, ok := names[e.Current]; !ok {
				e.Blocked = true
			}
			// Enabling auto mode resets Next to zero and wakes the scheduler. Keep
			// this short hand-off window visible as probing so the API does not
			// briefly report an enabled site as idle before the worker claims it.
			e.Probing = e.Mode == "auto" && (e.Next == 0 || s.probes.running(e.StationID, e.Version))
			cutoff := time.Now().Add(-2 * time.Minute).UnixMilli()
			for id, r := range e.Routes {
				r.Failures = slices.DeleteFunc(r.Failures, func(stamp int64) bool { return stamp < cutoff })
				if name, ok := names[id]; ok {
					r.Name = name
				} else if !r.Removed {
					delete(e.Routes, id)
				}
			}
			v.Sites = append(v.Sites, e)
		}
		return nil
	})
	return v, err
}
