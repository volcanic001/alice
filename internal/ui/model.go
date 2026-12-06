package ui

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/volcanic001/alice/internal/chat"
	"github.com/volcanic001/alice/internal/clipboard"
	"github.com/volcanic001/alice/internal/config"
	"github.com/volcanic001/alice/internal/memory"
	"github.com/volcanic001/alice/internal/provider"
	"github.com/volcanic001/alice/internal/search"
	"github.com/volcanic001/alice/internal/store"
	"github.com/volcanic001/alice/internal/usage"
	"github.com/volcanic001/alice/internal/weather"
)

var (
	coral             = lipgloss.Color("#FF7A90")
	lavender          = lipgloss.Color("#A995FF")
	ink               = lipgloss.Color("#E8E6F0")
	muted             = lipgloss.Color("#777184")
	surface           = lipgloss.Color("#25222C")
	mint              = lipgloss.Color("#7EE0C3") // color propio de los mensajes del usuario, contrasta con el lavanda de Alice
	userMarkerStyle   = lipgloss.NewStyle().Foreground(mint)
	userLabelStyle    = lipgloss.NewStyle().Bold(true).Foreground(mint)
	userContentStyle  = lipgloss.NewStyle().Foreground(mint)
	aliceStyle        = lipgloss.NewStyle().Foreground(ink).BorderLeft(true).BorderForeground(lavender).PaddingLeft(1).MarginTop(1)
	logoStyle         = lipgloss.NewStyle().Bold(true).Foreground(coral)
	mutedStyle        = lipgloss.NewStyle().Foreground(muted)
	listMarkerStyle   = lipgloss.NewStyle().Foreground(lavender)
	listMarkerPattern = regexp.MustCompile(`^(\s*)((?:\d+|[A-Za-z]|[IVXLCDMivxlcdm]+)[.)]|[•◦°])\s`)
)

type streamMsg chat.Event
type errMsg struct{ err error }
type copyMsg struct{ err error }

type screen int

const (
	chatScreen screen = iota
	historyScreen
	helpScreen
	statsScreen
	promptScreen
	modelScreen
)

const (
	horizontalMargin = 2
	maxColumnWidth   = 84
	helpText         = "Enter enviar · Ctrl+N nuevo · Ctrl+H historial · /help ayuda"
	copyTimeout      = 2 * time.Second
)

type columnLayout struct {
	contentWidth int
	leftMargin   int
	rightMargin  int
}
type Model struct {
	store            *store.Store
	provider         chat.Provider
	conversations    []chat.Conversation
	conversation     chat.Conversation
	messages         []chat.Message
	viewport         viewport.Model
	input            textarea.Model
	requestModel     string
	temperature      float64
	width, height    int
	stream           <-chan chat.Event
	cancel           context.CancelFunc
	usageRecords     []chat.UsageRecord
	pendingUsage     *chat.UsageRecord
	usageStore       *usage.Store
	draft            string
	weatherDisplay   string // /weather ya renderizado con lipgloss; burbuja aparte, no entra a m.messages
	busy             bool
	status           string
	thinkingFrame    int
	markdown         *glamour.TermRenderer
	markdownWidth    int
	markdownCache    map[string]string
	pages            []string
	currentPage      int
	totalPages       int
	anchorLine       int // línea donde empieza el último mensaje del usuario; la paginación corta ahí
	anchorPage       int // índice de la página que empieza en anchorLine
	screen           screen
	historyIndex     int
	deleteConfirm    bool
	renameActive     bool
	renameInput      textarea.Model
	searchActive     bool
	searchInput      textarea.Model
	promptInput      textarea.Model
	systemPrompt     string // prompt de sistema personalizado; vacío = comportamiento default
	clipboardWrite   func(context.Context, string) error
	clipboardTimeout time.Duration
	memory           *memory.Client
	memoryBaseURL    string // sobreescribe la URL de mem0 en pruebas; vacío = producción
	webSearch        *search.Client
	webSearchBaseURL string // sobreescribe la URL de Brave en pruebas; vacío = producción
	weather          *weather.Client
	requestCtx       context.Context
	lastUserContent  string
	lastTurnKind     turnKind          // qué tipo de turno fue el último enviado, para que /retry lo repita igual
	lastTurnConv     int64             // conversación de ese turno; en otra conversación /retry no lo usa
	deepSeek         provider.DeepSeek // provider original, para volver con "/venice-key clear"
	deepSeekModel    string
	veniceAPIKey     string
	veniceBaseURL    string
	veniceModel      string
	modelIndex       int
}

func New(database *store.Store, provider chat.Provider, requestModel string, temperature float64, usageStores ...*usage.Store) (Model, error) {
	var usageStore *usage.Store
	if len(usageStores) > 0 {
		usageStore = usageStores[0]
	}
	conversations, err := database.Conversations()
	if err != nil {
		return Model{}, err
	}
	if len(conversations) == 0 {
		conversation, err := database.CreateConversation()
		if err != nil {
			return Model{}, err
		}
		conversations = []chat.Conversation{conversation}
	}
	messages, err := database.Messages(conversations[0].ID)
	if err != nil {
		return Model{}, err
	}
	var usageRecords []chat.UsageRecord
	if usageStore != nil {
		usageRecords, _ = usageStore.Load()
	}
	input := textarea.New()
	input.Placeholder = "Escribe un mensaje…"
	input.Prompt = "› "
	input.CharLimit = 16000
	input.SetHeight(1)
	input.ShowLineNumbers = false
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(coral).Bold(true)
	input.KeyMap.InsertNewline.SetKeys("shift+enter", "ctrl+j")
	input.Focus()
	view := viewport.New(1, 1)
	model := Model{store: database, provider: provider, conversations: conversations, conversation: conversations[0], messages: messages, viewport: view, input: input, requestModel: requestModel, temperature: temperature, markdownCache: make(map[string]string), usageStore: usageStore, usageRecords: usageRecords, clipboardWrite: clipboard.Write, clipboardTimeout: copyTimeout}
	model.refresh()
	return model, nil
}

func (m Model) Init() tea.Cmd { return textarea.Blink }

func waitForEvent(events <-chan chat.Event) tea.Cmd {
	return func() tea.Msg {
		event, ok := <-events
		if !ok {
			return streamMsg(chat.Event{Done: true})
		}
		return streamMsg(event)
	}
}

func (m Model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	var commands []tea.Cmd
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = message.Width, message.Height
		m.resize()
	case tea.KeyMsg:
		key := message.String()
		if key == "ctrl+c" {
			if m.cancel != nil {
				m.cancel()
			}
			return m, tea.Quit
		}
		if m.screen == historyScreen && m.renameActive {
			return m.updateRename(message, key)
		}
		if m.screen == historyScreen && m.searchActive {
			return m.updateHistorySearch(message, key)
		}
		if m.screen == historyScreen && m.deleteConfirm {
			return m.updateHistory(key)
		}
		if m.screen == promptScreen {
			return m.updateSystemPrompt(message, key)
		}
		if m.screen == helpScreen {
			switch key {
			case "esc":
				return m.showChat()
			case "ctrl+n":
				if !m.busy {
					return m.newConversation()
				}
			case "ctrl+h":
				return m.showHistory()
			}
			return m, nil
		}
		if m.screen == statsScreen {
			if key == "esc" {
				return m.showChat()
			}
			return m, nil
		}
		if m.screen == modelScreen {
			return m.updateModelPicker(key)
		}
		if key == "ctrl+n" {
			if !m.busy {
				return m.newConversation()
			}
			return m, nil
		}
		if m.screen == historyScreen {
			return m.updateHistory(key)
		}
		switch key {
		case "esc":
			if m.busy && m.cancel != nil {
				m.cancel()
				m.busy = false
				m.requestCtx = nil
				m.status = "Respuesta cancelada"
				return m, nil
			}
		case "ctrl+h":
			return m.showHistory()
		case "enter":
			if !m.busy && strings.TrimSpace(m.input.Value()) != "" {
				return m.send()
			}
		case "ctrl+r":
			return m.retry()
		case "pgup":
			m.goToPage(m.currentPage - 1)
			return m, nil
		case "pgdown":
			m.goToPage(m.currentPage + 1)
			return m, nil
		case "home":
			m.goToPage(0)
			return m, nil
		case "end":
			m.goToPage(m.totalPages - 1)
			return m, nil
		case "alt+up":
			return m.openRelative(-1)
		case "alt+down":
			return m.openRelative(1)
		}
	case memoryContextMsg:
		if !m.busy {
			// Se canceló mientras mem0 respondía; no arrancar el stream.
			return m, nil
		}
		m.stream = m.provider.Stream(m.requestCtx, chat.Request{ConversationID: m.conversation.ID, Model: m.requestModel, Messages: message.messages, Temperature: m.temperature})
		return m, waitForEvent(m.stream)
	case memoryStoredMsg:
		// mem0 procesa en segundo plano; no hay nada que reflejar en la UI.
		return m, nil
	case memoryKeyCheckedMsg:
		if message.err != nil {
			m.status = "⚠ Clave guardada, pero mem0 no respondió:\n" + message.err.Error()
		} else {
			m.status = "✓ Memoria activada y verificada con mem0"
		}
		return m, nil
	case searchContextMsg:
		if !m.busy {
			// Se canceló mientras Brave respondía; no seguir la cadena.
			return m, nil
		}
		if message.err != nil {
			m.busy = false
			m.cancel = nil
			m.requestCtx = nil
			m.status = "⚠ No se pudo buscar en internet\n" + message.err.Error() + " · Ctrl+R para reintentar"
			return m, nil
		}
		var extra []chat.Message
		if message.context != "" {
			extra = append(extra, chat.Message{Role: "system", Content: message.context})
		}
		return m, m.fetchMemoryContext(m.requestCtx, m.lastUserContent, extra...)
	case searchKeyCheckedMsg:
		if message.err != nil {
			m.status = "⚠ Clave guardada, pero Brave no respondió:\n" + message.err.Error()
		} else {
			m.status = "✓ Búsqueda web activada y verificada con Brave"
		}
		return m, nil
	case weatherGeocodeMsg:
		if message.err != nil {
			m.status = "No se pudo buscar \"" + message.query + "\": " + message.err.Error()
			return m, nil
		}
		switch len(message.cities) {
		case 0:
			m.status = "No encontré \"" + message.query + "\". Probá con el nombre oficial completo (p. ej. \"San Juan Tepezontes\" en vez de solo \"Tepezontes\")."
		case 1:
			found := message.cities[0]
			city := config.WeatherCity{
				Name: found.Name, Country: found.Country, Admin1: found.Admin1,
				Latitude: found.Latitude, Longitude: found.Longitude, Timezone: found.Timezone,
			}
			if err := config.SaveWeatherCity(city); err != nil {
				m.status = err.Error()
				return m, nil
			}
			m.status = "✓ " + found.Name + ", " + found.Country + " guardada\nUsa /weather " + found.Name + " para ver el clima"
		default:
			m.status = weatherCityDisambiguation(message.query, message.cities)
		}
		return m, nil
	case weatherForecastMsg:
		if message.err != nil {
			m.status = "No se pudo consultar el clima: " + message.err.Error()
			return m, nil
		}
		m.weatherDisplay = formatForecast(message.city, message.forecast)
		m.status = "Listo"
		m.refresh()
		m.goToPage(m.anchorPage)
		return m, nil
	case streamMsg:
		event := chat.Event(message)
		if event.Err != nil {
			m.busy = false
			m.cancel = nil
			m.requestCtx = nil
			m.pendingUsage = nil
			if errors.Is(event.Err, context.Canceled) {
				m.status = "Respuesta cancelada · Ctrl+R para reintentar"
			} else {
				m.status = event.Err.Error() + " · Ctrl+R para reintentar"
			}
			// Descartar el texto parcial: no se guardó y /retry lo pide de nuevo.
			m.draft = ""
			m.refresh()
			return m, nil
		}
		if event.Text != "" {
			m.draft += event.Text
			// No saltar al final: la vista se queda donde está (normalmente
			// la página que empieza con el mensaje del usuario).
			m.refresh()
		}
		if event.Usage != nil {
			m.pendingUsage = event.Usage
		}
		if event.Done {
			m.busy = false
			m.cancel = nil
			m.requestCtx = nil
			usageSaved := true
			assistantContent := m.draft
			if m.draft != "" {
				if err := m.store.AddMessage(m.conversation.ID, "assistant", m.draft); err != nil {
					m.status = err.Error()
				}
				m.messages = append(m.messages, chat.Message{ConversationID: m.conversation.ID, Role: "assistant", Content: m.draft})
			}
			if m.pendingUsage != nil {
				record := *m.pendingUsage
				m.usageRecords = append(m.usageRecords, record)
				m.pendingUsage = nil
				if m.usageStore != nil {
					if err := m.usageStore.Append(record); err != nil {
						usageSaved = false
						m.status = err.Error()
					}
				}
			}
			m.draft = ""
			if usageSaved {
				m.status = "Listo"
			}
			m.refresh()
			return m, m.storeMemory(m.lastUserContent, assistantContent)
		}
		return m, waitForEvent(m.stream)
	case thinkingTickMsg:
		if !m.busy {
			return m, nil
		}
		m.thinkingFrame++
		return m, thinkingTick()
	case errMsg:
		m.status = message.err.Error()
	case copyMsg:
		if message.err != nil {
			m.status = clipboardUnavailableStatus()
		} else {
			m.status = "✓ Respuesta copiada"
		}
	}

	var command tea.Cmd
	if !m.busy {
		inputHeight := m.input.Height()
		m.input, command = m.input.Update(message)
		commands = append(commands, command)
		if m.input.Height() != inputHeight {
			m.resize()
		}
	}
	return m, tea.Batch(commands...)
}

func (m Model) send() (tea.Model, tea.Cmd) {
	content := strings.TrimSpace(m.input.Value())
	if next, command, handled := m.runLocalCommand(content); handled {
		return next, command
	}
	next, ctx, err := m.beginTurn(content)
	if err != nil {
		m.status = err.Error()
		return m, nil
	}
	next.status = "Alice está pensando…"
	return next, tea.Batch(next.fetchMemoryContext(ctx, content), thinkingTick())
}

// beginTurn registra el mensaje del usuario, pone a Alice en estado "ocupado"
// y arranca el contexto cancelable que comparten todos los pasos de este
// turno (búsqueda web, mem0 y finalmente el stream de DeepSeek). Lo usan
// tanto send() como /search — cada uno decide después con qué comando async
// arrancar la cadena.
func (m Model) beginTurn(content string) (Model, context.Context, error) {
	if err := m.store.AddMessage(m.conversation.ID, "user", content); err != nil {
		return m, nil, err
	}
	m.messages = append(m.messages, chat.Message{ConversationID: m.conversation.ID, Role: "user", Content: content})
	m.input.Reset()
	m.busy = true
	m.draft = ""
	m.weatherDisplay = ""
	m.pendingUsage = nil
	m.lastUserContent = content
	m.lastTurnKind = chatTurn
	m.lastTurnConv = m.conversation.ID
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.requestCtx = ctx
	m.refresh()
	// Ir a la página que empieza con el mensaje recién enviado.
	m.goToPage(m.anchorPage)
	return m, ctx, nil
}

// retry vuelve a pedir respuesta para el último mensaje del usuario cuando
// el turno anterior falló (sin internet, timeout, error del proveedor) y no
// llegó a guardarse ninguna respuesta. No duplica el mensaje: ya está en el
// historial, solo se repite la cadena mem0 → stream.
func (m Model) retry() (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	m.input.Reset()
	if len(m.messages) == 0 || m.messages[len(m.messages)-1].Role != "user" {
		m.status = "Nada que reintentar: la última pregunta ya tiene respuesta"
		return m, nil
	}
	content := m.messages[len(m.messages)-1].Content
	m.busy = true
	m.draft = ""
	m.weatherDisplay = ""
	m.pendingUsage = nil
	m.lastUserContent = content
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.requestCtx = ctx
	m.refresh()
	m.goToPage(m.anchorPage)
	// Si la pregunta fallida venía de /search o /news, repetir también la
	// búsqueda: sin ella el modelo respondería sin el contexto de internet.
	kind := chatTurn
	if m.lastTurnConv == m.conversation.ID {
		kind = m.lastTurnKind
	}
	if m.webSearch != nil {
		switch kind {
		case searchTurn:
			m.status = "Reintentando: buscando en internet…"
			return m, tea.Batch(m.fetchSearchContext(ctx, content), thinkingTick())
		case newsTurn:
			m.status = "Reintentando: buscando noticias…"
			return m, tea.Batch(m.fetchNewsContext(ctx, content), thinkingTick())
		}
	}
	m.lastTurnKind = chatTurn
	m.status = "Reintentando…"
	return m, tea.Batch(m.fetchMemoryContext(ctx, content), thinkingTick())
}

// turnKind distingue cómo empezó un turno, para que /retry repita los mismos
// pasos (búsqueda web o de noticias antes de mem0 y el stream).
type turnKind int

const (
	chatTurn turnKind = iota
	searchTurn
	newsTurn
)

// runLocalCommand handles exact, known commands and keeps unknown slash-led
// input local. Text that does not start with a slash follows the provider path.
func (m Model) runLocalCommand(content string) (tea.Model, tea.Cmd, bool) {
	switch content {
	case "/retry":
		next, command := m.retry()
		return next, command, true
	case "/help":
		m.input.Reset()
		next, command := m.showHelp()
		return next, command, true
	case "/stats":
		m.input.Reset()
		next, command := m.showStats()
		return next, command, true
	case "/new":
		m.input.Reset()
		next, command := m.newConversation()
		return next, command, true
	case "/history":
		m.input.Reset()
		next, command := m.showHistory()
		return next, command, true
	case "/copy":
		m.input.Reset()
		next, command := m.copyLastResponse()
		return next, command, true
	case "/model":
		m.input.Reset()
		next, command := m.showModelPicker()
		return next, command, true
	default:
		if strings.HasPrefix(content, "/memory") {
			m.input.Reset()
			argument := strings.TrimSpace(strings.TrimPrefix(content, "/memory"))
			next, command := m.handleMemoryCommand(argument)
			return next, command, true
		}
		// /search-key se revisa antes que /search porque "/search" es
		// prefijo literal de "/search-key".
		if strings.HasPrefix(content, "/search-key") {
			m.input.Reset()
			argument := strings.TrimSpace(strings.TrimPrefix(content, "/search-key"))
			next, command := m.handleSearchKeyCommand(argument)
			return next, command, true
		}
		if strings.HasPrefix(content, "/search") {
			m.input.Reset()
			query := strings.TrimSpace(strings.TrimPrefix(content, "/search"))
			next, command := m.beginWebSearch(query)
			return next, command, true
		}
		if strings.HasPrefix(content, "/news") {
			m.input.Reset()
			query := strings.TrimSpace(strings.TrimPrefix(content, "/news"))
			next, command := m.beginNews(query)
			return next, command, true
		}
		if strings.HasPrefix(content, "/prompt") {
			m.input.Reset()
			argument := strings.TrimSpace(strings.TrimPrefix(content, "/prompt"))
			next, command := m.handleSystemPromptCommand(argument)
			return next, command, true
		}
		if strings.HasPrefix(content, "/weather") {
			m.input.Reset()
			argument := strings.TrimSpace(strings.TrimPrefix(content, "/weather"))
			next, command := m.handleWeatherCommand(argument)
			return next, command, true
		}
		if strings.HasPrefix(content, "/venice-key") {
			m.input.Reset()
			argument := strings.TrimSpace(strings.TrimPrefix(content, "/venice-key"))
			next, command := m.handleVeniceKeyCommand(argument)
			return next, command, true
		}
		if strings.HasPrefix(content, "/") {
			command := strings.Fields(content)[0]
			m.input.Reset()
			m.status = fmt.Sprintf("Comando desconocido: %s\nUsa /help para ver los comandos disponibles.", command)
			return m, nil, true
		}
		return m, nil, false
	}
}

func (m Model) copyLastResponse() (tea.Model, tea.Cmd) {
	for i := len(m.messages) - 1; i >= 0; i-- {
		if m.messages[i].Role != "assistant" {
			continue
		}
		content := m.messages[i].Content
		return m, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), m.clipboardTimeout)
			defer cancel()
			return copyMsg{err: m.clipboardWrite(ctx, content)}
		}
	}
	m.status = "No hay ninguna respuesta para copiar."
	return m, nil
}

func clipboardUnavailableStatus() string {
	if runtime.GOOS == "android" {
		return "✗ Portapapeles no disponible · /copy requiere Termux:API en Android"
	}
	return "✗ Portapapeles no disponible"
}

func (m Model) showStats() (tea.Model, tea.Cmd) {
	m.screen = statsScreen
	return m, nil
}

func (m Model) showHistory() (tea.Model, tea.Cmd) {
	m.screen = historyScreen
	m.historyIndex = m.currentConversationIndex()
	return m, nil
}

func (m Model) showHelp() (tea.Model, tea.Cmd) {
	m.screen = helpScreen
	return m, nil
}

func (m Model) showChat() (tea.Model, tea.Cmd) {
	m.screen = chatScreen
	return m, m.input.Focus()
}

func (m Model) openRelative(delta int) (tea.Model, tea.Cmd) {
	return m.openConversation(m.currentConversationIndex() + delta)
}

func (m Model) currentConversationIndex() int {
	for i, conversation := range m.conversations {
		if conversation.ID == m.conversation.ID {
			return i
		}
	}
	return 0
}

func (m Model) openConversation(index int) (tea.Model, tea.Cmd) {
	if index < 0 || index >= len(m.conversations) {
		return m, nil
	}
	m.conversation = m.conversations[index]
	messages, err := m.store.Messages(m.conversation.ID)
	if err != nil {
		m.status = err.Error()
		return m, nil
	}
	m.messages = messages
	m.screen = chatScreen
	m.weatherDisplay = ""
	if m.searchActive {
		m.searchActive = false
		m.searchInput.Reset()
	}
	m.refresh()
	m.goToPage(m.totalPages - 1)
	return m, m.input.Focus()
}

func (m Model) newConversation() (tea.Model, tea.Cmd) {
	conversation, err := m.store.CreateConversation()
	if err != nil {
		m.status = err.Error()
		return m, nil
	}
	m.conversations = append([]chat.Conversation{conversation}, m.conversations...)
	m.conversation, m.messages = conversation, nil
	m.screen = chatScreen
	m.weatherDisplay = ""
	m.refresh()
	return m, m.input.Focus()
}

func (m Model) updateHistory(key string) (tea.Model, tea.Cmd) {
	if m.deleteConfirm {
		switch key {
		case "y", "Y":
			return m.deleteSelectedConversation()
		case "n", "N", "esc":
			m.deleteConfirm = false
		}
		return m, nil
	}

	switch key {
	case "ctrl+h", "esc":
		return m.showChat()
	case "/":
		m.searchInput = newHistorySearchInput(m.viewport.Width)
		m.searchActive = true
		m.historyIndex = 0
		return m, m.searchInput.Focus()
	case "d", "delete", "backspace":
		if m.selectedHistoryConversationIndex() >= 0 {
			m.deleteConfirm = true
		}
	case "r":
		if index := m.selectedHistoryConversationIndex(); index >= 0 {
			m.renameInput = newRenameInput(m.conversations[index].Title, m.viewport.Width)
			m.renameActive = true
			return m, m.renameInput.Focus()
		}
	case "up":
		if m.historyIndex > 0 {
			m.historyIndex--
		}
	case "down":
		if m.historyIndex < len(m.historyResults())-1 {
			m.historyIndex++
		}
	case "enter":
		if index := m.selectedHistoryConversationIndex(); index >= 0 {
			return m.openConversation(index)
		}
	}
	return m, nil
}

func newHistorySearchInput(width int) textarea.Model {
	input := textarea.New()
	input.Prompt = "> "
	input.SetHeight(1)
	input.SetWidth(max(1, width))
	input.ShowLineNumbers = false
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(coral).Bold(true)
	return input
}

// historyResults derives the visible list from the conversations already held
// by the UI. It deliberately does not read from storage.
func (m Model) historyResults() []int {
	query := strings.ToLower(strings.TrimSpace(m.searchInput.Value()))
	results := make([]int, 0, len(m.conversations))
	for index, conversation := range m.conversations {
		if !m.searchActive || strings.Contains(strings.ToLower(conversation.Title), query) {
			results = append(results, index)
		}
	}
	return results
}

func (m Model) selectedHistoryConversationIndex() int {
	results := m.historyResults()
	if m.historyIndex < 0 || m.historyIndex >= len(results) {
		return -1
	}
	return results[m.historyIndex]
}

func (m *Model) normalizeHistorySelection() {
	results := m.historyResults()
	if len(results) == 0 {
		m.historyIndex = 0
		return
	}
	m.historyIndex = min(max(0, m.historyIndex), len(results)-1)
}

func (m Model) updateHistorySearch(message tea.Msg, key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		m.searchActive = false
		m.searchInput.Reset()
		m.historyIndex = m.currentConversationIndex()
		m.normalizeHistorySelection()
		return m, nil
	case "up":
		if m.historyIndex > 0 {
			m.historyIndex--
		}
		return m, nil
	case "down":
		if m.historyIndex < len(m.historyResults())-1 {
			m.historyIndex++
		}
		return m, nil
	case "enter":
		if index := m.selectedHistoryConversationIndex(); index >= 0 {
			return m.openConversation(index)
		}
		return m, nil
	}

	selectedID := int64(0)
	if index := m.selectedHistoryConversationIndex(); index >= 0 {
		selectedID = m.conversations[index].ID
	}
	var command tea.Cmd
	m.searchInput, command = m.searchInput.Update(message)
	if selectedID != 0 {
		for resultIndex, conversationIndex := range m.historyResults() {
			if m.conversations[conversationIndex].ID == selectedID {
				m.historyIndex = resultIndex
				return m, command
			}
		}
	}
	m.normalizeHistorySelection()
	return m, command
}

func newRenameInput(title string, width int) textarea.Model {
	input := textarea.New()
	input.Prompt = "> "
	input.SetValue(title)
	input.CursorEnd()
	input.SetHeight(1)
	input.SetWidth(max(1, width))
	input.ShowLineNumbers = false
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(coral).Bold(true)
	return input
}

func (m Model) updateRename(message tea.Msg, key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		m.renameActive = false
		return m, nil
	case "enter":
		title := strings.TrimSpace(m.renameInput.Value())
		m.renameActive = false
		if title == "" {
			m.status = "El título no puede estar vacío"
			return m, nil
		}
		index := m.selectedHistoryConversationIndex()
		if index < 0 {
			return m, nil
		}
		selected := &m.conversations[index]
		if err := m.store.RenameConversation(selected.ID, title); err != nil {
			m.status = err.Error()
			return m, nil
		}
		selected.Title = title
		if selected.ID == m.conversation.ID {
			m.conversation.Title = title
		}
		m.normalizeHistorySelection()
		return m, nil
	}
	var command tea.Cmd
	m.renameInput, command = m.renameInput.Update(message)
	return m, command
}

func (m Model) deleteSelectedConversation() (tea.Model, tea.Cmd) {
	selectedIndex := m.selectedHistoryConversationIndex()
	if selectedIndex < 0 {
		m.deleteConfirm = false
		return m, nil
	}

	deleted := m.conversations[selectedIndex]
	if err := m.store.DeleteConversation(deleted.ID); err != nil {
		m.deleteConfirm = false
		m.status = err.Error()
		return m, nil
	}

	m.conversations = append(m.conversations[:selectedIndex], m.conversations[selectedIndex+1:]...)
	m.normalizeHistorySelection()
	m.deleteConfirm = false

	if deleted.ID != m.conversation.ID {
		return m, nil
	}
	if len(m.conversations) > 0 {
		selectedIndex = m.selectedHistoryConversationIndex()
		if selectedIndex < 0 {
			selectedIndex = 0
		}
		m.conversation = m.conversations[selectedIndex]
		messages, err := m.store.Messages(m.conversation.ID)
		if err != nil {
			m.status = err.Error()
			return m, nil
		}
		m.messages = messages
		m.refresh()
		return m, nil
	}

	conversation, err := m.store.CreateConversation()
	if err != nil {
		m.status = err.Error()
		return m, nil
	}
	m.conversations = []chat.Conversation{conversation}
	m.conversation, m.messages = conversation, nil
	m.historyIndex = 0
	m.normalizeHistorySelection()
	m.refresh()
	return m, nil
}

func (m *Model) resize() {
	layout := m.columnLayout()
	m.viewport.Width = layout.contentWidth
	m.input.SetWidth(layout.contentWidth)
	if m.renameActive {
		m.renameInput.SetWidth(layout.contentWidth)
	}
	if m.searchActive {
		m.searchInput.SetWidth(layout.contentWidth)
	}
	if m.screen == promptScreen {
		m.promptInput.SetWidth(layout.contentWidth)
		m.promptInput.SetHeight(max(5, m.height-10))
	}
	m.viewport.Height = m.conversationHeight()
	m.refresh()
}

func (m Model) columnLayout() columnLayout {
	contentWidth := min(m.width-horizontalMargin*2, maxColumnWidth)
	if contentWidth < 1 {
		contentWidth = 1
	}
	remaining := m.width - contentWidth
	if remaining < 0 {
		remaining = 0
	}
	leftMargin := remaining / 2
	return columnLayout{
		contentWidth: contentWidth,
		leftMargin:   leftMargin,
		rightMargin:  remaining - leftMargin,
	}
}

func (m Model) placeColumn(column string) string {
	indent := strings.Repeat(" ", m.columnLayout().leftMargin)
	return indent + strings.ReplaceAll(column, "\n", "\n"+indent)
}

// statusLine antepone la barra de trabajo al estado mientras Alice responde.
// La reserva de ancho se mantiene aunque la animación esté detenida, para que
// el alto de la conversación no salte al empezar o terminar una respuesta.
func (m Model) statusLine() string {
	page := mutedStyle.Render(fmt.Sprintf("pág %d/%d", m.currentPage+1, m.totalPages))
	status := mutedStyle.Render(m.status) + "  " + page
	if !m.busy {
		return status
	}
	return thinkingBar(m.thinkingFrame) + "  " + status
}

func (m Model) conversationHeight() int {
	header := m.chatHeader(m.viewport.Width)
	status := m.statusLine()
	headerLines := lipgloss.Height(lipgloss.NewStyle().Width(m.viewport.Width).Render(header))
	statusLines := lipgloss.Height(lipgloss.NewStyle().Width(m.viewport.Width).Render(status))
	inputLines := lipgloss.Height(lipgloss.NewStyle().Width(m.viewport.Width).BorderTop(true).Render(m.input.View()))
	helpLines := lipgloss.Height(lipgloss.NewStyle().Width(m.viewport.Width).Render(compactFooter(m.viewport.Width)))
	return max(4, m.height-headerLines-statusLines-inputLines-helpLines)
}

func (m *Model) refresh() {
	messageWidth := max(10, m.viewport.Width)
	markdownWidth := max(10, messageWidth-2)
	var body strings.Builder
	if len(m.messages) == 0 && m.draft == "" {
		body.WriteString("\n" + logoStyle.Render("Hola, soy Alice.") + "\n" + mutedStyle.Render("¿En qué puedo ayudarte hoy?"))
	}
	m.anchorLine = 0
	for _, message := range m.messages {
		if message.Role == "user" {
			// renderUserMessage empieza con "\n": el encabezado "Tú" está una
			// línea más abajo del final actual del cuerpo.
			m.anchorLine = strings.Count(body.String(), "\n") + 1
			body.WriteString(renderUserMessage(message.Content, messageWidth))
		} else {
			body.WriteString(aliceStyle.Width(messageWidth).Render("Alice\n" + m.renderMarkdown(message.Content, markdownWidth)))
		}
		body.WriteString("\n")
	}
	if m.draft != "" {
		body.WriteString(aliceStyle.Width(messageWidth).Render("Alice\n" + m.draft + " ▌"))
	}
	if m.weatherDisplay != "" {
		// El clima es lo último que pidió el usuario: anclar ahí la página,
		// igual que con un mensaje, para no saltar al final.
		m.anchorLine = strings.Count(body.String(), "\n") + 1
		body.WriteString("\n" + aliceStyle.Width(messageWidth).Render("Clima\n"+m.weatherDisplay))
	}
	m.setPages(body.String())
}

func renderUserMessage(content string, width int) string {
	contentWidth := max(1, width-2)
	wrapped := xansi.Wrap(content, contentWidth, "")
	contentLines := strings.Split(wrapped, "\n")
	for index, line := range contentLines {
		contentLines[index] = "  " + userContentStyle.Render(line)
	}
	indented := strings.Join(contentLines, "\n")
	header := userMarkerStyle.Render("┊") + " " + userLabelStyle.Render("Tú")
	return "\n" + header + "\n" + indented
}

func (m *Model) setPages(content string) {
	lines := strings.Split(content, "\n")
	linesPerPage := max(1, m.viewport.Height)
	anchor := m.anchorLine
	if anchor <= 0 || anchor >= len(lines) || strings.TrimSpace(strings.Join(lines[:anchor], "")) == "" {
		// Sin contenido real antes del mensaje (p. ej. el primer mensaje de
		// la conversación): no hace falta cortar, evita una página vacía.
		anchor = 0
	}
	m.pages = make([]string, 0, (len(lines)+linesPerPage-1)/linesPerPage+1)
	// Lo anterior al último mensaje del usuario se pagina desde el principio;
	// desde ese mensaje en adelante, las páginas arrancan en él. Así la
	// respuesta en curso puede crecer sin desplazar la página del mensaje.
	for start := 0; start < anchor; start += linesPerPage {
		end := min(start+linesPerPage, anchor)
		m.pages = append(m.pages, strings.Join(lines[start:end], "\n"))
	}
	m.anchorPage = len(m.pages)
	for start := anchor; start < len(lines); start += linesPerPage {
		end := min(start+linesPerPage, len(lines))
		m.pages = append(m.pages, strings.Join(lines[start:end], "\n"))
	}
	if len(m.pages) == 0 {
		m.pages = []string{""}
	}
	m.totalPages = len(m.pages)
	if m.currentPage >= m.totalPages {
		m.currentPage = m.totalPages - 1
	}
	if m.currentPage < 0 {
		m.currentPage = 0
	}
	m.showCurrentPage()
}

func (m *Model) goToPage(page int) {
	if page < 0 || page >= m.totalPages || page == m.currentPage {
		return
	}
	m.currentPage = page
	m.showCurrentPage()
}

func (m *Model) showCurrentPage() {
	if m.totalPages == 0 {
		return
	}
	m.viewport.SetContent(m.pages[m.currentPage])
	m.viewport.GotoTop()
}

func (m *Model) renderMarkdown(source string, width int) string {
	if m.markdown == nil || m.markdownWidth != width {
		style := markdownStyle()
		renderer, err := glamour.NewTermRenderer(glamour.WithStyles(style), glamour.WithWordWrap(width))
		if err != nil {
			return source
		}
		m.markdown = renderer
		m.markdownWidth = width
		m.markdownCache = make(map[string]string)
	}
	if rendered, ok := m.markdownCache[source]; ok {
		return rendered
	}
	rendered, err := m.markdown.Render(source)
	if err != nil {
		return source
	}
	rendered = colorListMarkers(rendered)
	rendered = strings.Trim(rendered, "\n")
	m.markdownCache[source] = rendered
	return rendered
}

func colorListMarkers(rendered string) string {
	lines := strings.Split(rendered, "\n")
	for index, line := range lines {
		plain := xansi.Strip(line)
		markerStart, markerEnd, ok := listMarkerRange(plain)
		if !ok {
			continue
		}
		rawStart, startOK := rawOffsetForPlainByte(line, markerStart)
		rawEnd, endOK := rawOffsetForPlainByte(line, markerEnd)
		if !startOK || !endOK {
			continue
		}
		marker := plain[markerStart:markerEnd]
		lines[index] = line[:rawStart] + listMarkerStyle.Render(marker) + line[rawEnd:]
	}
	return strings.Join(lines, "\n")
}

func listMarkerRange(line string) (int, int, bool) {
	match := listMarkerPattern.FindStringSubmatchIndex(line)
	if match == nil {
		return 0, 0, false
	}
	return match[4], match[5], true
}

func rawOffsetForPlainByte(value string, target int) (int, bool) {
	rawOffset, plainOffset := 0, 0
	state := byte(xansi.NormalState)
	for rawOffset < len(value) {
		if plainOffset == target {
			return rawOffset, true
		}
		sequence, width, size, nextState := xansi.DecodeSequence(value[rawOffset:], state, nil)
		if size <= 0 {
			return 0, false
		}
		if width > 0 {
			if plainOffset+len(sequence) > target {
				return 0, false
			}
			plainOffset += len(sequence)
		}
		rawOffset += size
		state = nextState
	}
	return rawOffset, plainOffset == target
}

func markdownStyle() ansi.StyleConfig {
	style := styles.DarkStyleConfig
	zero := uint(0)
	one := uint(1)
	bold := true
	italic := true
	text := "#E8E6F0"
	heading := "#A995FF"
	accent := "#FF7A90"
	mutedText := "#777184"
	quote := "│ "

	style.Document.Margin = &zero
	style.Document.BlockPrefix = ""
	style.Document.BlockSuffix = ""
	style.Document.Color = &text
	style.BlockQuote.Indent = &one
	style.BlockQuote.IndentToken = &quote
	style.BlockQuote.Color = &mutedText
	style.List.LevelIndent = 2
	style.Heading.BlockSuffix = "\n"
	style.Heading.Color = &heading
	style.Heading.Bold = &bold
	style.H1.Prefix, style.H1.Suffix = "", ""
	style.H1.BackgroundColor = nil
	style.H1.Color = &accent
	style.H2.Prefix, style.H3.Prefix = "", ""
	style.H2.Color, style.H3.Color = &heading, &heading
	style.H4.Prefix, style.H5.Prefix, style.H6.Prefix = "", "", ""
	style.H4.Color, style.H5.Color, style.H6.Color = &heading, &heading, &mutedText
	style.H6.Bold = &bold
	style.Strong.Bold = &bold
	style.Emph.Italic = &italic
	style.Item.BlockPrefix = "• "
	style.Code.Color = &accent
	style.CodeBlock.Margin = &zero
	style.CodeBlock.Indent = &one
	style.Link.Color = &heading
	style.LinkText.Color = &heading
	return style
}

func (m Model) View() string {
	if m.width == 0 {
		return "Iniciando Alice…"
	}
	if m.screen == historyScreen {
		return m.historyView()
	}
	if m.screen == helpScreen {
		return m.helpView()
	}
	if m.screen == statsScreen {
		return m.statsView()
	}
	if m.screen == promptScreen {
		return m.promptView()
	}
	if m.screen == modelScreen {
		return m.modelPickerView()
	}
	header := m.chatHeader(m.viewport.Width)
	main := lipgloss.NewStyle().Width(m.viewport.Width).Render(lipgloss.JoinVertical(lipgloss.Left,
		lipgloss.NewStyle().Width(m.viewport.Width).Render(header),
		m.viewport.View(),
		lipgloss.NewStyle().Width(m.viewport.Width).Render(m.statusLine()),
		lipgloss.NewStyle().BorderTop(true).BorderForeground(surface).Render(m.input.View()),
		mutedStyle.Render(compactFooter(m.viewport.Width)),
	))
	return m.placeColumn(main)
}

func (m Model) helpView() string {
	var body strings.Builder
	body.WriteString(logoStyle.Render("◆ ALICE") + " · " + mutedStyle.Render("AYUDA") + "\n\n")
	body.WriteString(logoStyle.Render("COMANDOS") + "\n")
	body.WriteString("/help        Mostrar ayuda\n/stats       Uso de la API\n/new         Nuevo chat\n/history     Historial\n/copy        Copiar última respuesta\n/retry       Reintentar la última pregunta si falló (también Ctrl+R)\n/model       Elegir el modelo activo (DeepSeek / Venice)\n\n")
	body.WriteString("/memory      Ver estado de la memoria (mem0)\n/memory <key> Activar/cambiar la memoria\n/memory clear Desactivar la memoria\n\n")
	body.WriteString("/search <pregunta>   Buscar en internet y responder\n/news <tema>         Noticias de últimas 24h y responder\n/search-key          Ver estado de la búsqueda web (Brave)\n/search-key <key>    Activar/cambiar la clave de Brave\n/search-key clear    Desactivar la búsqueda web\n\n")
	body.WriteString("/weather                Clima en tu ciudad default\n/weather <ciudad>       Clima de una ciudad guardada (nombre o parte)\n/weather add <ciudad>   Guardar una ciudad\n/weather list           Ver ciudades guardadas\n/weather remove <ciudad> Quitar una ciudad\n\n")
	body.WriteString("/prompt        Editar el prompt de sistema en una pantalla dedicada\n/prompt <texto> Definir el prompt de sistema directamente\n/prompt clear  Quitar el prompt de sistema\n\n")
	body.WriteString("/venice-key          Ver estado de Venice\n/venice-key <key>    Activar/cambiar la clave de Venice\n/venice-key clear    Desactivar Venice (vuelve a DeepSeek)\n\n")
	body.WriteString(logoStyle.Render("ATAJOS") + "\n")
	body.WriteString("Ctrl+N       Nuevo chat\nCtrl+H       Historial\n\n")
	body.WriteString(logoStyle.Render("NAVEGACIÓN") + "\n")
	body.WriteString("Enter        Enviar\nShift+Enter  Salto de línea\nPgUp/PgDn    Cambiar página\nHome/End     Inicio / final\nEsc          Volver\n")
	column := lipgloss.NewStyle().Width(m.viewport.Width).Render(body.String())
	return m.placeColumn(column)
}

func compactFooter(width int) string {
	if width < 1 {
		return ""
	}
	runes := []rune(helpText)
	if len(runes) <= width {
		return helpText
	}
	if width == 1 {
		return "…"
	}
	return string(runes[:width-1]) + "…"
}

func (m Model) historyView() string {
	var body strings.Builder
	body.WriteString(logoStyle.Render("◆ ALICE") + " · " + mutedStyle.Render("HISTORIAL") + "\n\n")
	if m.searchActive {
		body.WriteString("Buscar:\n" + m.searchInput.View() + "\n\n")
	}
	results := m.historyResults()
	if len(m.conversations) == 0 {
		body.WriteString(mutedStyle.Render("Sin conversaciones") + "\n")
	} else if len(results) == 0 {
		body.WriteString(mutedStyle.Render("Sin resultados") + "\n")
	} else {
		for resultIndex, conversationIndex := range results {
			conversation := m.conversations[conversationIndex]
			prefix := "  "
			style := mutedStyle
			if resultIndex == m.historyIndex {
				prefix = "● "
				style = lipgloss.NewStyle().Foreground(lavender).Bold(true)
			}
			title := conversation.Title
			available := max(1, m.viewport.Width-4)
			if len([]rune(title)) > available {
				title = string([]rune(title)[:max(0, available-1)]) + "…"
			}
			body.WriteString(style.Render(prefix+title) + "\n")
		}
	}
	if m.deleteConfirm {
		if index := m.selectedHistoryConversationIndex(); index >= 0 {
			body.WriteString("\n" + lipgloss.NewStyle().Foreground(coral).Render(fmt.Sprintf("Borrar %q? y/n", m.conversations[index].Title)) + "\n")
		}
	}
	if m.renameActive {
		body.WriteString("\nRenombrar:\n" + m.renameInput.View() + "\n")
	}
	help := "↑/↓ seleccionar · Enter abrir · / buscar · r renombrar · d borrar · Esc volver"
	if m.searchActive {
		help = "↑/↓ seleccionar · Enter abrir · Esc limpiar"
	}
	body.WriteString("\n" + mutedStyle.Render(help))
	column := lipgloss.NewStyle().Width(m.viewport.Width).Render(body.String())
	return m.placeColumn(column)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m Model) Debug() string { return fmt.Sprintf("%dx%d", m.width, m.height) }
