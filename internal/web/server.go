// Package web 提供内嵌的网页：自动拓扑图、连线核对、告警与设备详情。
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"time"

	"topodisc/internal/discovery"
	"topodisc/internal/sim"
)

//go:embed static
var staticFS embed.FS

// Server 持有一个持续运行的模拟器，按节拍推进并周期性重算拓扑。
type Server struct {
	eng    *sim.Engine
	design []sim.DesignEdge
	scale  string
	seed   int64
	loss   float64
	topo   *discovery.Topology
}

func buildScale(name string) sim.Scale {
	for _, sc := range sim.Scales() {
		if sc.Name == name {
			return sc
		}
	}
	return sim.Scales()[1]
}

func newServer(scaleName string, seed int64, loss float64) *Server {
	sc := buildScale(scaleName)
	br := sim.BuildHealthy(seed, sc)
	sim.InjectPlan(br, sc)
	br.Engine.SetLoss(loss, loss/2)
	return &Server{eng: br.Engine, design: br.Design, scale: scaleName, seed: seed, loss: loss}
}

// Serve 启动 HTTP 服务并驱动模拟器。
func Serve(addr, scale string, seed int64, loss float64) error {
	srv := newServer(scale, seed, loss)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/topology", srv.handleTopology)
	mux.HandleFunc("/api/control", srv.handleControl)

	// 模拟时钟：每 250ms 墙钟推进 1s 模拟时间，页面每 2s 刷新。
	go srv.tickLoop()

	fmt.Printf("topodisc 网页已启动: http://localhost%s （规模 %s，种子 %d，丢包 %.0f%%）\n",
		addr, scale, seed, loss*100)
	return http.ListenAndServe(addr, mux)
}

func (s *Server) tickLoop() {
	const step = 250 * time.Millisecond
	ticker := time.NewTicker(step)
	for range ticker.C {
		s.eng.Advance(time.Second)
		s.topo = discovery.Run(s.eng.Snapshot(), s.design)
	}
}

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	if s.topo == nil {
		s.topo = discovery.Run(s.eng.Snapshot(), s.design)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{
		"topology": s.topo,
		"simNow":   s.eng.Now().String(),
		"scale":    s.scale,
		"seed":     s.seed,
		"loss":     s.loss,
		"stats":    s.eng.Stats(),
	})
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Action string  `json:"action"`
		Loss   float64 `json:"loss"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch req.Action {
	case "set-loss":
		s.loss = req.Loss
		s.eng.SetLoss(req.Loss, req.Loss/2)
	case "reset":
		ns := newServer(s.scale, s.seed, s.loss)
		s.eng = ns.eng
		s.design = ns.design
		s.topo = nil
	}
	w.WriteHeader(http.StatusNoContent)
}
