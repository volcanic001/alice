package ui

import (
	"errors"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/volcanic001/alice/internal/chat"
)

func TestRetryResendsLastUserMessageWithoutDuplicating(t *testing.T) {
	provider := &scriptedProvider{events: []chat.Event{{Text: "parcial"}, {Err: errors.New("sin conexión")}}}
	model := newMemoryTestModel(t, provider)

	model.input.SetValue("hola")
	next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = drive(t, next.(Model), command, func(m Model) bool { return !m.busy })
	if len(model.messages) != 1 || model.draft != "" {
		t.Fatalf("tras el fallo: mensajes=%#v draft=%q", model.messages, model.draft)
	}

	provider.events = []chat.Event{{Text: "respuesta"}, {Done: true}}
	next, command = model.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	model = next.(Model)
	if !model.busy || command == nil {
		t.Fatalf("Ctrl+R no arrancó el reintento: busy=%v", model.busy)
	}
	model = drive(t, model, command, func(m Model) bool { return !m.busy })

	if len(model.messages) != 2 || model.messages[0].Content != "hola" || model.messages[1].Content != "respuesta" {
		t.Fatalf("historial tras reintento: %#v", model.messages)
	}
	last := provider.requests[len(provider.requests)-1].Messages
	userCount := 0
	for _, message := range last {
		if message.Role == "user" {
			userCount++
		}
	}
	if userCount != 1 {
		t.Fatalf("el reintento duplicó el mensaje del usuario: %#v", last)
	}

	next, command = model.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	model = next.(Model)
	if model.busy || command != nil {
		t.Fatal("Ctrl+R reintentó una pregunta que ya tenía respuesta")
	}
}

func TestRetryCommandWorksFromInput(t *testing.T) {
	provider := &scriptedProvider{events: []chat.Event{{Err: errors.New("sin conexión")}}}
	model := newMemoryTestModel(t, provider)
	model.input.SetValue("hola")
	next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = drive(t, next.(Model), command, func(m Model) bool { return !m.busy })

	provider.events = []chat.Event{{Text: "ok"}, {Done: true}}
	model.input.SetValue("/retry")
	next, command = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = drive(t, next.(Model), command, func(m Model) bool { return !m.busy })
	if len(model.messages) != 2 || model.messages[1].Content != "ok" || model.input.Value() != "" {
		t.Fatalf("/retry: mensajes=%#v input=%q", model.messages, model.input.Value())
	}
}
