package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// stubDesktop is a desktop that always shows one status field and accepts every
// action.
type stubDesktop struct{}

func (stubDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	val := "ready"
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return computer.Observation{
		ID:       "obs-1",
		Epoch:    s.Epoch,
		Complete: true,
		Surface: computer.OSWindowSurface(computer.Window{
			ID:         7,
			PID:        100,
			Title:      "Demo",
			Foreground: true,
			Bounds:     computer.Bounds{X: 0, Y: 0, Width: 800, Height: 600},
		}),
		Screenshot: &computer.Screenshot{MIMEType: "image/png", Width: 2, Height: 2, Base64: base64.StdEncoding.EncodeToString(buf.Bytes())},
		Nodes: []computer.Node{
			{
				ID:      "n1",
				Role:    "text_field",
				Name:    "Status",
				Value:   &val,
				Enabled: true,
				Bounds:  &computer.Bounds{X: 10, Y: 10, Width: 100, Height: 24},
			},
		},
	}, nil
}

func (stubDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	val := "ready"
	return computer.Node{
		ID:      "n1",
		Role:    sel.Role,
		Name:    sel.Name,
		Value:   &val,
		Enabled: true,
	}, nil
}

func (stubDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}

func (stubDesktop) Approve(_ context.Context, _ computer.Session, _ computer.Action) (string, error) {
	return "appr-1", nil
}

func (stubDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (stubDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (stubDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}
