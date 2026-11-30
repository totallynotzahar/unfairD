package sensors

import (
	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

// CompositorSensor inspects running processes to determine the active graphical stack
// ("wayland", "x11", or "none").
type CompositorSensor struct {
	proc procfs.Reader
}

// NewCompositorSensor creates a CompositorSensor backed by proc.
func NewCompositorSensor(proc procfs.Reader) *CompositorSensor {
	return &CompositorSensor{proc: proc}
}

// Detect scans /proc and returns the detected compositor stack info.
func (c *CompositorSensor) Detect() (compositor.StackInfo, error) {
	procs, err := c.proc.ListProcesses()
	if err != nil {
		return compositor.StackInfo{Kind: compositor.StackNone}, err
	}
	return compositor.DetectStack(procs), nil
}

// CurrentStack returns the active StackKind ("wayland", "x11", or "none").
func (c *CompositorSensor) CurrentStack() compositor.StackKind {
	info, err := c.Detect()
	if err != nil {
		return compositor.StackNone
	}
	return info.Kind
}
