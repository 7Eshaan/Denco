package tui

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/7Eshaan/Denco/internal/engine"
	"github.com/7Eshaan/Denco/internal/ipc"
)

func BenchmarkRenderAndDraw(b *testing.B) {
	now := time.Now()
	m := &model{
		w:        140,
		h:        40,
		color:    true,
		conn:     connUp,
		haveData: true,
		now:      now,
		status: ipc.Status{
			PID: 1234,
			Overview: engine.Overview{
				StartedAt:    now.Add(-time.Hour),
				Torrents:     30,
				DownloadRate: 12_500_000,
				UploadRate:   2_100_000,
				Peers:        85,
				DHT:          true,
				DHTNodes:     180,
				ByState: map[engine.State]int{
					engine.StateDownloading: 5,
					engine.StateSeeding:     25,
				},
			},
		},
	}
	for i := 0; i < 30; i++ {
		m.torrents = append(m.torrents, engine.Torrent{
			ID:           i + 1,
			Name:         fmt.Sprintf("Ubuntu-24.04-LTS-Desktop-amd64-Release-%02d.iso", i+1),
			State:        engine.StateDownloading,
			HasMetadata:  true,
			WantedBytes:  4_000_000_000,
			DoneBytes:    int64(i+1) * 100_000_000,
			DownloadRate: 2_500_000,
			UploadRate:   420_000,
			ETA:          10 * time.Minute,
			Peers:        15,
			Ratio:        0.85,
		})
	}
	sc := newScreen(io.Discard)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.torrents[0].DoneBytes += 16384
		lines := m.render()
		if err := sc.draw(lines); err != nil {
			b.Fatal(err)
		}
	}
}
