package collector

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	dwr910m "github.com/alirezasn3/dlink-dwr-910m-api"
	"golang.zx2c4.com/wireguard/wgctrl"
	"opiz3-router/internal/config"
	"opiz3-router/internal/state"
	"opiz3-router/internal/sysinfo"
)

// Start keeps store up to date until ctx is cancelled.
func Start(ctx context.Context, cfg config.Config, store *state.Store) error {
	wgc, e := newWGClient()
	if e != nil {
		log.Printf("collector: wgctrl unavailable: %v", e)
	} else if wgc != nil {
		go func() {
			<-ctx.Done()
			wgc.Close()
		}()
	}

	dwr := dwr910m.New("http://"+cfg.Modem.Address, 2*time.Second)
	links := &linkCollector{cfg: cfg, prev: map[string]counterSample{}}

	if wgc != nil {
		wg := &wireguardCollector{name: cfg.WireGuard.Interface, client: wgc, prev: map[string]counterSample{}}
		go every(ctx, time.Second, func() { wg.collect(store) })
	}

	go every(ctx, 2*time.Second, func() { links.collect(store) })
	go every(ctx, 3*time.Second, func() { collectModem(dwr, store) })
	go every(ctx, 5*time.Second, func() { collectClients(cfg, store) })
	go every(ctx, 5*time.Second, func() { collectSystem(store) })
	return nil
}

func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		fn()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type counterSample struct {
	at     time.Time
	rx, tx uint64
}

func rates(prev, cur counterSample) (float64, float64) {
	dt := cur.at.Sub(prev.at).Seconds()
	if prev.at.IsZero() || dt <= 0 || cur.rx < prev.rx || cur.tx < prev.tx {
		return 0, 0
	}
	return float64(cur.rx-prev.rx) / dt, float64(cur.tx-prev.tx) / dt
}

type linkCollector struct {
	cfg  config.Config
	prev map[string]counterSample
}

type wireguardCollector struct {
	name   string
	client *wgctrl.Client
	prev   map[string]counterSample
}

func cleanModemText(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "&nbsp;", " ")), " ")
}

func collectModem(dwr *dwr910m.DWR910M, store *state.Store) {
	var m state.Modem
	st, e := dwr.GetStatus()
	if e != nil {
		m.Error = e.Error()
	} else {
		m = state.Modem{
			Reachable:        true,
			NetworkType:      cleanModemText(st.NetworkType),
			SignalStrength:   cleanModemText(st.SignalStrength),
			SignalLevel:      st.SignalStrengthLevel,
			IPAddress:        cleanModemText(st.IPAddress),
			Uptime:           cleanModemText(st.Uptime),
			ConnectedDevices: st.ConnectedDevices,
			SoftwareVersion:  cleanModemText(st.SoftwareVersion),
		}
	}
	store.Update(func(s *state.Snapshot) { s.Modem = m })
}

func collectSystem(store *state.Store) {
	var sys state.System
	sys.Hostname, _ = os.Hostname()
	if data, e := os.ReadFile("/proc/sys/kernel/osrelease"); e == nil {
		sys.Kernel = strings.TrimSpace(string(data))
	}
	if data, e := os.ReadFile("/proc/uptime"); e == nil {
		sys.UptimeSeconds, _ = sysinfo.ParseUptime(string(data))
	}
	if data, e := os.ReadFile("/proc/loadavg"); e == nil {
		sys.Load, _ = sysinfo.ParseLoadavg(string(data))
	}
	if f, e := os.Open("/proc/meminfo"); e == nil {
		sys.MemTotal, sys.MemAvailable, _ = sysinfo.ParseMeminfo(f)
		f.Close()
	}
	if data, e := os.ReadFile("/sys/class/thermal/thermal_zone0/temp"); e == nil {
		if t, e := sysinfo.ParseMilliCelsius(string(data)); e == nil {
			sys.TemperatureC = &t
		}
	}
	store.Update(func(s *state.Snapshot) { s.System = sys })
}
