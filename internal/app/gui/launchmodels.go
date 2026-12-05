package gui

import (
	"context"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type launchModelState struct {
	picker  *modelPickerState
	catalog *ggui.StateValue[*launchModelCatalog]
}

type launchModelTarget struct{ nodeID, agent string }

type launchModelCatalog struct {
	target  launchModelTarget
	loading bool
	models  []*protocol.AgentModel
	err     error
}

func newLaunchModelState() launchModelState {
	return launchModelState{
		picker:  newModelPickerState(),
		catalog: ggui.State[*launchModelCatalog](nil),
	}
}

func (s launchModelState) reset() {
	s.picker.query.Set("")
	s.picker.open.Set(false)
	s.catalog.Set(nil)
}

func launchModelPicker(m *model, id string, l *launchState, target ggui.Readable[launchModelTarget], available ggui.Readable[bool]) ggui.Widget {
	state := l.Models
	load := func(refresh bool) {
		if !ggui.Peek(available) {
			return
		}
		key := ggui.Peek(target)
		pending := &launchModelCatalog{target: key, loading: true}
		state.catalog.Set(pending)
		agent, _ := agentspec.SplitTarget(key.agent)
		req := &protocol.ListAgentModels{NodeId: m.remoteID(key.nodeID), Agent: agent, Refresh: refresh}
		fetch(m, 55*time.Second, func(ctx context.Context, c *client.Client) (*protocol.AgentModels, error) {
			res, err := c.ListAgentModels(ctx, req)
			if !refresh && err == nil && len(res.GetModels()) == 0 {
				// The user opened the picker; a cache miss may now probe the agent.
				req.Refresh = true
				return c.ListAgentModels(ctx, req)
			}
			return res, err
		}, func(res *protocol.AgentModels, err error) {
			if m.launches[id] != l || ggui.Peek(target) != key || ggui.Peek(state.catalog) != pending {
				return
			}
			state.catalog.Set(&launchModelCatalog{target: key, models: res.GetModels(), err: err})
		})
	}
	ggui.Effect(func() ggui.Cleanup {
		key := target.Get()
		catalog := ggui.Peek(state.catalog)
		if key == (launchModelTarget{}) || (catalog != nil && catalog.target != key) {
			state.reset()
		} else if !available.Get() {
			state.picker.open.Set(false)
		} else if state.picker.open.Get() && catalog == nil {
			load(false)
		}
		return nil
	})
	current := l.Form.Field(func(f *newSession) *string { return &f.Model })
	return ggui.If(available, func() ggui.Widget {
		trigger := ggui.Reactive(func() ggui.Widget {
			model := current.Get()
			if catalog := state.catalog.Get(); catalog != nil && catalog.target == target.Get() {
				return modelChip("omp", model, true, catalog.models...)
			}
			return modelChip("omp", model, true)
		})
		body := ggui.Reactive(func() ggui.Widget {
			catalog := state.catalog.Get()
			if catalog == nil || catalog.loading || catalog.target != target.Get() {
				return widget.Box(widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading models…")).Size(13))).Gap(8).Align(widget.AlignCenter)).Pad(12)
			}
			if len(catalog.models) > 0 {
				list := modelPickerList(state.picker, catalog.models, current.Get(), func(id string) {
					if ggui.Peek(available) && ggui.Peek(target) == catalog.target && ggui.Peek(state.catalog) == catalog {
						f := ggui.Peek(l.Form)
						f.NodeID, f.Model = catalog.target.nodeID, id
						l.Form.Set(f)
					}
				})
				return widget.AutoFocus(list)
			}
			label := T("No models available")
			var detail ggui.Widget
			if catalog.err != nil {
				label = T("Could not load models")
				detail = muted(widget.Text(nodeErr(catalog.err)).Size(12))
			}
			return widget.Box(widget.Column(
				widget.Row(widget.Expanded(widget.Text(label).Size(13)), ui.Button(T("Retry"), func() { load(true) }).Outline()).Gap(8).Align(widget.AlignCenter),
				detail,
			).Gap(6).Stretch()).Pad(12)
		})
		return pickerPopover(trigger, state.picker, body, T("Model"))
	})
}
