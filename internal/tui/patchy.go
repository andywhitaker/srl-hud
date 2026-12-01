package tui

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"srl-hud/internal/model"
	"srl-hud/internal/parser"
)

//go:embed assets/patchy.png
var patchyPNGBytes []byte

const (
	patchyKittyImageID1 = 42
	patchyKittyImageID2 = 43
	patchySpriteCols    = 17
	patchySpriteRows    = 12
	patchyTickInterval  = 50 * time.Millisecond
	patchyIntroText     = "Hi, I'm Patchy, your SR Linux assistant."
)

// Jump-up and jump-down vertical offsets (in terminal rows).
// Positive dy pushes Patchy down below the bottom edge (clipped as he emerges/dives);
// negative dy lifts him into a bouncy cartoon hop above his resting position (dy = 0).
var (
	patchyEnterOffsets = []int{10, 6, 2, -2, -2, -1, 0}
	patchyExitOffsets  = []int{-2, -1, 2, 6, 10, 12}
)

type patchyPhase int

const (
	patchyPhaseHidden patchyPhase = iota
	patchyPhaseEntering
	patchyPhaseVisible
	patchyPhaseExiting
)

type patchyTickMsg struct {
	seq uint64
}

type patchyState struct {
	renderMode        PatchyRenderMode
	phase             patchyPhase
	frame             int
	animSeq           uint64
	message           string
	introduced        bool
	consecutiveSpaces int
	charsSinceTrigger int
	kittyNeedsClear   bool
	kittyRepaintGen   uint64
	kittyCurID        int // double-buffered active Kitty image ID (42 or 43)
	kittyPrevID       int // previous frame's Kitty image ID to delete after placing kittyCurID
	kittyPrevDY       int // previous frame's vertical offset for exposed-row repainting
	kittyHasPrevDY    bool
}

func (p *patchyState) active() bool {
	return p.phase == patchyPhaseEntering || p.phase == patchyPhaseVisible
}

func (p *patchyState) visible() bool {
	return p.phase != patchyPhaseHidden
}

func (p *patchyState) currentOffsetY() int {
	switch p.phase {
	case patchyPhaseEntering:
		if p.frame >= 0 && p.frame < len(patchyEnterOffsets) {
			return patchyEnterOffsets[p.frame]
		}
		return 0
	case patchyPhaseExiting:
		if p.frame >= 0 && p.frame < len(patchyExitOffsets) {
			return patchyExitOffsets[p.frame]
		}
		return patchySpriteRows
	case patchyPhaseVisible:
		return 0
	default:
		return patchySpriteRows
	}
}

func (p *patchyState) showBubble() bool {
	switch p.phase {
	case patchyPhaseVisible:
		return true
	case patchyPhaseEntering:
		// Pop the speech bubble open as Patchy hits the apex of his jump.
		return p.frame >= 3
	default:
		return false
	}
}

func schedulePatchyTickCmd(seq uint64) tea.Cmd {
	return tea.Tick(patchyTickInterval, func(time.Time) tea.Msg {
		return patchyTickMsg{seq: seq}
	})
}

// kittyDeleteImageSequence deletes a specific Kitty image ID and its placements.
func kittyDeleteImageSequence(imageID int) string {
	return fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", imageID)
}

// kittyDeletePatchyDataSequence deletes both double-buffered Patchy image IDs (42 & 43).
func kittyDeletePatchyDataSequence() string {
	return kittyDeleteImageSequence(patchyKittyImageID1) + kittyDeleteImageSequence(patchyKittyImageID2)
}

// patchyCell represents one terminal cell of the fallback Patchy sprite.
type patchyCell struct {
	transparent bool
	rendered    string
}

type patchySpriteCacheKey struct {
	mode      PatchyRenderMode
	trueColor bool
}

type patchyKittySliceKey struct {
	imageID int
	visRows int
}

var (
	patchyImgOnce       sync.Once
	patchyImg           image.Image
	patchyImgW          int
	patchyImgH          int
	patchyCacheMu       sync.Mutex
	patchyGridMap       = make(map[patchySpriteCacheKey][][]patchyCell)
	patchyPNGSliceMap   = make(map[int][]byte)
	patchyKittySliceMap = make(map[patchyKittySliceKey]string)
)

func loadPatchyImage() (image.Image, int, int) {
	patchyImgOnce.Do(func() {
		img, _, err := image.Decode(bytes.NewReader(patchyPNGBytes))
		if err == nil && img != nil {
			patchyImg = img
			b := img.Bounds()
			patchyImgW = b.Dx()
			patchyImgH = b.Dy()
		}
	})
	return patchyImg, patchyImgW, patchyImgH
}

// getKittyPatchySliceSequence returns a cached, universally compatible Kitty Graphics
// Protocol `a=T` (transmit + display) escape sequence for the top `visRows` rows of Patchy
// using the given double-buffered imageID (42 or 43).
func getKittyPatchySliceSequence(imageID, visRows int) string {
	if visRows < 1 {
		return ""
	}
	if visRows > patchySpriteRows {
		visRows = patchySpriteRows
	}
	if imageID == 0 {
		imageID = patchyKittyImageID1
	}

	key := patchyKittySliceKey{imageID: imageID, visRows: visRows}
	patchyCacheMu.Lock()
	if cached, ok := patchyKittySliceMap[key]; ok {
		patchyCacheMu.Unlock()
		return cached
	}
	pngData := patchyPNGSliceMap[visRows]
	patchyCacheMu.Unlock()

	if len(pngData) == 0 {
		pngData = encodePatchySlicePNG(visRows)
		if len(pngData) == 0 {
			return ""
		}
		patchyCacheMu.Lock()
		patchyPNGSliceMap[visRows] = pngData
		patchyCacheMu.Unlock()
	}

	seq := buildKittyTransmitDisplaySeq(pngData, imageID, patchySpriteCols, visRows)

	patchyCacheMu.Lock()
	patchyKittySliceMap[key] = seq
	patchyCacheMu.Unlock()
	return seq
}

func encodePatchySlicePNG(visRows int) []byte {
	img, w, h := loadPatchyImage()
	if img == nil || w <= 0 || h <= 0 {
		return patchyPNGBytes
	}

	// Target native cell-matched PNG dimensions (~8x16 px per cell = 136x192 full frame)
	// so animation frames stay crisp and lightweight over SSH.
	dstW := 136
	fullH := 192
	dstH := fullH * visRows / patchySpriteRows
	if dstH < 1 {
		dstH = 1
	}

	srcH := float64(h) * float64(visRows) / float64(patchySpriteRows)
	b := img.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	scaleX := float64(w) / float64(dstW)
	scaleY := srcH / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		sy0 := float64(b.Min.Y) + float64(dy)*scaleY
		sy1 := float64(b.Min.Y) + float64(dy+1)*scaleY
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if iy0 < b.Min.Y {
			iy0 = b.Min.Y
		}
		if iy1 > b.Max.Y {
			iy1 = b.Max.Y
		}
		for dx := 0; dx < dstW; dx++ {
			sx0 := float64(b.Min.X) + float64(dx)*scaleX
			sx1 := float64(b.Min.X) + float64(dx+1)*scaleX
			ix0 := int(math.Floor(sx0))
			ix1 := int(math.Ceil(sx1))
			if ix0 < b.Min.X {
				ix0 = b.Min.X
			}
			if ix1 > b.Max.X {
				ix1 = b.Max.X
			}
			var sumR, sumG, sumB, sumA, area float64
			for iy := iy0; iy < iy1; iy++ {
				wy := math.Min(sy1, float64(iy+1)) - math.Max(sy0, float64(iy))
				if wy <= 0 {
					continue
				}
				for ix := ix0; ix < ix1; ix++ {
					wx := math.Min(sx1, float64(ix+1)) - math.Max(sx0, float64(ix))
					if wx <= 0 {
						continue
					}
					wt := wx * wy
					r16, g16, b16, a16 := img.At(ix, iy).RGBA()
					af := float64(a16) / 65535.0
					if a16 > 0 {
						sumR += (float64(r16) / 257.0) * wt
						sumG += (float64(g16) / 257.0) * wt
						sumB += (float64(b16) / 257.0) * wt
					}
					sumA += af * wt
					area += wt
				}
			}
			if area <= 0 || sumA/area < 0.04 {
				dst.SetNRGBA(dx, dy, color.NRGBA{0, 0, 0, 0})
				continue
			}
			dst.SetNRGBA(dx, dy, color.NRGBA{
				R: clampU8(sumR / sumA),
				G: clampU8(sumG / sumA),
				B: clampU8(sumB / sumA),
				A: clampU8((sumA / area) * 255.0),
			})
		}
	}

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, dst); err != nil {
		return patchyPNGBytes
	}
	return buf.Bytes()
}

func buildKittyTransmitDisplaySeq(pngData []byte, imageID, cols, rows int) string {
	encoded := base64.StdEncoding.EncodeToString(pngData)
	const chunkSize = 4096
	if len(encoded) <= chunkSize {
		return fmt.Sprintf("\x1b_Ga=T,f=100,t=d,i=%d,c=%d,r=%d,C=1,q=2;%s\x1b\\",
			imageID, cols, rows, encoded)
	}
	var sb strings.Builder
	for offset := 0; offset < len(encoded); offset += chunkSize {
		end := offset + chunkSize
		more := 1
		if end >= len(encoded) {
			end = len(encoded)
			more = 0
		}
		chunk := encoded[offset:end]
		if offset == 0 {
			fmt.Fprintf(&sb, "\x1b_Ga=T,f=100,t=d,i=%d,c=%d,r=%d,C=1,q=2,m=%d;%s\x1b\\",
				imageID, cols, rows, more, chunk)
		} else {
			fmt.Fprintf(&sb, "\x1b_Gm=%d;%s\x1b\\", more, chunk)
		}
	}
	return sb.String()
}

func (m *Model) effectivePatchyRenderMode() PatchyRenderMode {
	if m.colorProfile == colorprofile.Ascii {
		return PatchyRenderASCII
	}
	if m.patchy.renderMode == PatchyRenderAuto {
		return PatchyRenderHalfBlock
	}
	return m.patchy.renderMode
}

func getPatchyFallbackGrid(mode PatchyRenderMode, colProf colorprofile.Profile) [][]patchyCell {
	if mode == PatchyRenderASCII || colProf == colorprofile.Ascii {
		return buildASCIIPatchyGrid()
	}
	trueColor := colProf == colorprofile.TrueColor
	key := patchySpriteCacheKey{mode: mode, trueColor: trueColor}

	patchyCacheMu.Lock()
	if cached, ok := patchyGridMap[key]; ok {
		patchyCacheMu.Unlock()
		return cached
	}
	patchyCacheMu.Unlock()

	img, _, _ := loadPatchyImage()
	grid := buildHalfBlockPatchyGrid(img, patchySpriteCols, patchySpriteRows, trueColor)

	patchyCacheMu.Lock()
	patchyGridMap[key] = grid
	patchyCacheMu.Unlock()
	return grid
}

// buildHalfBlockPatchyGrid downsamples patchy.png into a cols x (rows*2) pixel grid
// and encodes every pair of vertical pixels into a single Unicode half-block cell (▀/▄).
func buildHalfBlockPatchyGrid(img image.Image, cols, rows int, trueColor bool) [][]patchyCell {
	if img == nil {
		return buildASCIIPatchyGrid()
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	pixH := rows * 2

	sample := func(px, py int) (color.NRGBA, bool) {
		sx0 := float64(b.Min.X) + float64(px)*float64(w)/float64(cols)
		sx1 := float64(b.Min.X) + float64(px+1)*float64(w)/float64(cols)
		sy0 := float64(b.Min.Y) + float64(py)*float64(h)/float64(pixH)
		sy1 := float64(b.Min.Y) + float64(py+1)*float64(h)/float64(pixH)

		ix0 := int(math.Floor(sx0))
		ix1 := int(math.Ceil(sx1))
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if ix0 < b.Min.X {
			ix0 = b.Min.X
		}
		if ix1 > b.Max.X {
			ix1 = b.Max.X
		}
		if iy0 < b.Min.Y {
			iy0 = b.Min.Y
		}
		if iy1 > b.Max.Y {
			iy1 = b.Max.Y
		}

		var sumR, sumG, sumB, sumA, area float64
		for iy := iy0; iy < iy1; iy++ {
			wy := math.Min(sy1, float64(iy+1)) - math.Max(sy0, float64(iy))
			if wy <= 0 {
				continue
			}
			for ix := ix0; ix < ix1; ix++ {
				wx := math.Min(sx1, float64(ix+1)) - math.Max(sx0, float64(ix))
				if wx <= 0 {
					continue
				}
				wt := wx * wy
				r16, g16, b16, a16 := img.At(ix, iy).RGBA()
				af := float64(a16) / 65535.0
				if a16 > 0 {
					sumR += (float64(r16) / 257.0) * wt
					sumG += (float64(g16) / 257.0) * wt
					sumB += (float64(b16) / 257.0) * wt
				}
				sumA += af * wt
				area += wt
			}
		}
		if area <= 0 || sumA/area < 0.30 {
			return color.NRGBA{}, false
		}
		return color.NRGBA{
			R: clampU8(sumR / sumA),
			G: clampU8(sumG / sumA),
			B: clampU8(sumB / sumA),
			A: 255,
		}, true
	}

	grid := make([][]patchyCell, rows)
	for r := 0; r < rows; r++ {
		row := make([]patchyCell, cols)
		for c := 0; c < cols; c++ {
			top, topOK := sample(c, r*2)
			bot, botOK := sample(c, r*2+1)
			switch {
			case !topOK && !botOK:
				row[c] = patchyCell{transparent: true}
			case topOK && botOK:
				row[c] = patchyCell{rendered: fgANSI(top, trueColor) + bgANSI(bot, trueColor) + "▀\x1b[0m"}
			case topOK:
				row[c] = patchyCell{rendered: fgANSI(top, trueColor) + "▀\x1b[0m"}
			default:
				row[c] = patchyCell{rendered: fgANSI(bot, trueColor) + "▄\x1b[0m"}
			}
		}
		grid[r] = row
	}
	return grid
}

func buildASCIIPatchyGrid() [][]patchyCell {
	art := []string{
		"     .-----.     ",
		"    / (o)(o)\\    ",
		"   |  /   \\  |   ",
		" [==]-\\   /  |   ",
		"       [===]-.+  ",
		"      / ||   \\|  ",
		"     |  ||  [==] ",
		"     |  ||   |   ",
		"     |  ||   |   ",
		"      \\____ /    ",
		"                 ",
		"                 ",
	}
	grid := make([][]patchyCell, len(art))
	for r, line := range art {
		runes := []rune(line)
		row := make([]patchyCell, patchySpriteCols)
		for c := 0; c < patchySpriteCols; c++ {
			if c >= len(runes) || runes[c] == ' ' {
				row[c] = patchyCell{transparent: true}
			} else {
				row[c] = patchyCell{rendered: string(runes[c])}
			}
		}
		grid[r] = row
	}
	return grid
}

func clampU8(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func fgANSI(c color.NRGBA, trueColor bool) string {
	if trueColor {
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.R, c.G, c.B)
	}
	return fmt.Sprintf("\x1b[38;5;%dm", rgbToANSI256(c.R, c.G, c.B))
}

func bgANSI(c color.NRGBA, trueColor bool) string {
	if trueColor {
		return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c.R, c.G, c.B)
	}
	return fmt.Sprintf("\x1b[48;5;%dm", rgbToANSI256(c.R, c.G, c.B))
}

func rgbToANSI256(r, g, b uint8) int {
	if absDiffU8(r, g) < 10 && absDiffU8(g, b) < 10 && absDiffU8(r, b) < 10 {
		if r < 8 {
			return 16
		}
		if r > 248 {
			return 231
		}
		return 232 + int(math.Round(float64(r-8)/247.0*24.0))
	}
	ri := int(math.Round(float64(r) / 255.0 * 5.0))
	gi := int(math.Round(float64(g) / 255.0 * 5.0))
	bi := int(math.Round(float64(b) / 255.0 * 5.0))
	return 16 + 36*ri + 6*gi + bi
}

func absDiffU8(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

// buildPatchyMessage returns Clippy-style unhelpful help text tailored to the
// user's current SR Linux datastore mode and configuration/state context.
func buildPatchyMessage(cliCtx model.CLIContext, res resolvedContext) string {
	subject := patchySectionSubject(cliCtx, res)
	if cliCtx.Datastore == model.DatastoreCandidate {
		return fmt.Sprintf("It looks like you're trying to configure %s. Would you like some help?", subject)
	}
	return fmt.Sprintf("Looks like you're working on %s. Would you like some help?", subject)
}

func patchySectionSubject(cliCtx model.CLIContext, res resolvedContext) string {
	schemaPath := model.NormalizePath(res.SchemaPath)
	if schemaPath == "" || schemaPath == "/" {
		if len(cliCtx.ActivePath) > 0 {
			schemaPath = model.NormalizePath("/" + strings.Join(cliCtx.ActivePath, "/"))
		} else if len(cliCtx.PromptPath) > 0 {
			schemaPath = model.NormalizePath("/" + strings.Join(cliCtx.PromptPath, "/"))
		}
	}
	if schemaPath == "" || schemaPath == "/" {
		if cliCtx.Datastore == model.DatastoreState {
			return "operational state"
		}
		return "SR Linux"
	}

	activeSegs := cliCtx.ActivePath
	if len(activeSegs) == 0 {
		activeSegs = cliCtx.PromptPath
	}

	switch {
	case strings.HasPrefix(schemaPath, "/interface/subinterface/ipv4"):
		return "IPv4 on a subinterface"
	case strings.HasPrefix(schemaPath, "/interface/subinterface/ipv6"):
		return "IPv6 on a subinterface"
	case strings.HasPrefix(schemaPath, "/interface/subinterface"):
		return "a subinterface"
	case strings.HasPrefix(schemaPath, "/interface"):
		if name := extractPathKey(activeSegs, "interface"); name != "" {
			return "interface " + name
		}
		return "an interface"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/bgp-evpn"):
		return "BGP EVPN"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/bgp-vpn"):
		return "BGP-VPN"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/bgp"):
		return "BGP peering"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/ospf"):
		return "OSPF routing"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/isis"):
		return "IS-IS routing"
	case strings.HasPrefix(schemaPath, "/network-instance/protocols/static-routes"):
		return "static routes"
	case strings.HasPrefix(schemaPath, "/network-instance/route-table"):
		return "the route table"
	case strings.HasPrefix(schemaPath, "/network-instance"):
		if name := extractPathKey(activeSegs, "network-instance"); name != "" {
			return "network-instance " + name
		}
		return "a network-instance"
	case strings.HasPrefix(schemaPath, "/routing-policy/prefix-set"):
		return "a prefix-set"
	case strings.HasPrefix(schemaPath, "/routing-policy/policy"):
		return "a routing policy"
	case strings.HasPrefix(schemaPath, "/routing-policy"):
		return "routing policy"
	case strings.HasPrefix(schemaPath, "/tunnel-interface"):
		return "a VXLAN tunnel interface"
	case strings.HasPrefix(schemaPath, "/acl"):
		return "an ACL filter"
	case strings.HasPrefix(schemaPath, "/bfd"):
		return "BFD"
	case strings.HasPrefix(schemaPath, "/qos"):
		return "QoS"
	case strings.HasPrefix(schemaPath, "/system/lldp"):
		return "LLDP"
	case strings.HasPrefix(schemaPath, "/system/ntp"):
		return "NTP"
	case strings.HasPrefix(schemaPath, "/system/aaa"):
		return "AAA authentication"
	case strings.HasPrefix(schemaPath, "/system/gnmi-server"):
		return "the gNMI server"
	case strings.HasPrefix(schemaPath, "/system"):
		return "system settings"
	case strings.HasPrefix(schemaPath, "/platform"):
		return "platform hardware"
	}

	parts := strings.Split(strings.Trim(schemaPath, "/"), "/")
	if len(parts) > 0 {
		last := parts[len(parts)-1]
		if last != "" {
			return last
		}
	}
	return "SR Linux"
}

func extractPathKey(segs []string, keyword string) string {
	for i := 0; i < len(segs)-1; i++ {
		if segs[i] == keyword {
			val := strings.Trim(segs[i+1], `"'`)
			if val != "" && !strings.HasPrefix(val, "-") {
				return val
			}
		}
	}
	return ""
}

func (p *patchyState) swapKittyBuffer(prevDY int, hasPrev bool) {
	if p.kittyCurID == patchyKittyImageID1 {
		p.kittyPrevID = patchyKittyImageID1
		p.kittyCurID = patchyKittyImageID2
	} else if p.kittyCurID == patchyKittyImageID2 {
		p.kittyPrevID = patchyKittyImageID2
		p.kittyCurID = patchyKittyImageID1
	} else {
		p.kittyPrevID = 0
		p.kittyCurID = patchyKittyImageID1
	}
	p.kittyPrevDY = prevDY
	p.kittyHasPrevDY = hasPrev
	p.kittyRepaintGen++
}

// refreshKittyAfterScreenUpdate re-emits Patchy's double-buffered Kitty placement whenever
// an external screen update (such as a realtime gNMI Live Telemetry RX/TX refresh on the
// right pane, PTY output, or resize) occurs while Patchy is landed. Because Bubble Tea
// repaints entire terminal rows (left + divider + right), a right-pane update on a row
// sharing Patchy's vertical band would otherwise overwrite a 1-row slice of Patchy with spaces.
func (m *Model) refreshKittyAfterScreenUpdate(msg tea.Msg) {
	if m.patchy.phase != patchyPhaseVisible || !m.hudOpen || !m.layout.ShowHUD {
		return
	}
	if m.effectivePatchyRenderMode() != PatchyRenderKitty {
		return
	}
	switch ev := msg.(type) {
	case patchyTickMsg:
		return
	case tea.MouseMsg:
		if ev.Action == tea.MouseActionMotion && !m.draggingDivider {
			return
		}
	}
	m.patchy.swapKittyBuffer(0, false)
}

// triggerPatchy starts or re-engages Patchy's jump-up animation with a fresh
// context-aware message.
func (m *Model) triggerPatchy() tea.Cmd {
	ctx := m.cliCtx
	res := m.resolved
	if m.emu != nil {
		lines, cursorRow, _ := extractContextScreenLines(m.emu)
		liveCtx := parser.ParsePromptAndLineWithWidth(lines, cursorRow, m.emu.Width())
		if liveCtx.Datastore != "" || len(liveCtx.PromptPath) > 0 || len(liveCtx.Tokens) > 0 {
			ctx = liveCtx
			res = resolveActiveContext(liveCtx, m.cfg.Schema)
		}
	}
	msg := buildPatchyMessage(ctx, res)
	if !m.patchy.introduced {
		m.patchy.introduced = true
		msg = patchyIntroText + "\n\n" + msg
	}
	m.patchy.message = msg
	m.patchy.charsSinceTrigger = 0
	m.patchy.kittyNeedsClear = false

	if m.patchy.phase == patchyPhaseVisible || m.patchy.phase == patchyPhaseEntering {
		return nil
	}

	prevDY := m.patchy.currentOffsetY()
	hasPrev := m.patchy.phase == patchyPhaseExiting
	startFrame := 0
	if hasPrev {
		bestIdx := 0
		bestDist := 999
		for i, off := range patchyEnterOffsets {
			d := off - prevDY
			if d < 0 {
				d = -d
			}
			if d < bestDist {
				bestDist = d
				bestIdx = i
			}
		}
		startFrame = bestIdx
	}

	m.patchy.phase = patchyPhaseEntering
	m.patchy.frame = startFrame
	m.patchy.animSeq++
	m.patchy.swapKittyBuffer(prevDY, hasPrev)
	return schedulePatchyTickCmd(m.patchy.animSeq)
}

// dismissPatchy starts Patchy's cartoon hop-and-dive exit animation.
func (m *Model) dismissPatchy() tea.Cmd {
	if !m.patchy.active() {
		return nil
	}
	prevDY := m.patchy.currentOffsetY()
	m.patchy.phase = patchyPhaseExiting
	m.patchy.frame = 0
	m.patchy.animSeq++
	m.patchy.swapKittyBuffer(prevDY, true)
	return schedulePatchyTickCmd(m.patchy.animSeq)
}

// hidePatchyImmediately hides Patchy without animating (used when the HUD is closed).
func (m *Model) hidePatchyImmediately() {
	wasVisible := m.patchy.visible()
	m.patchy.phase = patchyPhaseHidden
	m.patchy.frame = 0
	m.patchy.animSeq++
	m.patchy.consecutiveSpaces = 0
	m.patchy.charsSinceTrigger = 0
	m.patchy.kittyCurID = 0
	m.patchy.kittyPrevID = 0
	m.patchy.kittyHasPrevDY = false
	if wasVisible {
		m.patchy.kittyNeedsClear = true
		m.patchy.kittyRepaintGen++
	}
}

// handlePatchyTickMsg advances Patchy's enter/exit jump animation frames.
func (m *Model) handlePatchyTickMsg(msg patchyTickMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.patchy.animSeq {
		return m, nil
	}

	prevDY := m.patchy.currentOffsetY()

	switch m.patchy.phase {
	case patchyPhaseEntering:
		nextFrame := m.patchy.frame + 1
		if nextFrame >= len(patchyEnterOffsets)-1 {
			// Land cleanly on the final resting frame (dy = 0) and stop ticking so we
			// never trigger an extra post-landing repaint that would erase the Kitty image.
			m.patchy.phase = patchyPhaseVisible
			m.patchy.frame = len(patchyEnterOffsets) - 1
			m.patchy.swapKittyBuffer(prevDY, true)
			return m, nil
		}
		m.patchy.frame = nextFrame
		m.patchy.swapKittyBuffer(prevDY, true)
		return m, schedulePatchyTickCmd(m.patchy.animSeq)

	case patchyPhaseExiting:
		nextFrame := m.patchy.frame + 1
		if nextFrame >= len(patchyExitOffsets)-1 {
			// Fully below the bottom edge -> hide cleanly, repaint entire band, delete images.
			m.patchy.phase = patchyPhaseHidden
			m.patchy.frame = 0
			m.patchy.kittyCurID = 0
			m.patchy.kittyPrevID = 0
			m.patchy.kittyHasPrevDY = false
			m.patchy.kittyNeedsClear = true
			m.patchy.kittyRepaintGen++
			return m, nil
		}
		m.patchy.frame = nextFrame
		m.patchy.swapKittyBuffer(prevDY, true)
		return m, schedulePatchyTickCmd(m.patchy.animSeq)
	}

	return m, nil
}

// trackPatchyCLIKey observes CLI-bound keystrokes to trigger Patchy on double-Space
// (only while the right HUD is active) and dismiss him when the user erases the second
// space or presses Enter (or clears the line).
func (m *Model) trackPatchyCLIKey(msg tea.KeyMsg) tea.Cmd {
	if !m.hudOpen || !m.layout.ShowHUD {
		m.hidePatchyImmediately()
		return nil
	}
	switch msg.Type {
	case tea.KeySpace:
		if m.patchy.active() {
			m.patchy.charsSinceTrigger++
			return nil
		}
		if m.patchy.consecutiveSpaces >= 1 {
			m.patchy.consecutiveSpaces = 2
			return m.triggerPatchy()
		}
		m.patchy.consecutiveSpaces = 1
		return nil

	case tea.KeyEnter, tea.KeyCtrlC, tea.KeyCtrlU:
		m.patchy.consecutiveSpaces = 0
		m.patchy.charsSinceTrigger = 0
		return m.dismissPatchy()

	case tea.KeyBackspace:
		if m.patchy.active() {
			if m.patchy.charsSinceTrigger == 0 {
				m.patchy.consecutiveSpaces = 1
				return m.dismissPatchy()
			}
			m.patchy.charsSinceTrigger--
			return nil
		}
		if m.patchy.consecutiveSpaces > 0 {
			m.patchy.consecutiveSpaces--
		}
		return nil

	case tea.KeyRunes:
		if len(msg.Runes) == 1 && msg.Runes[0] == ' ' {
			if m.patchy.active() {
				m.patchy.charsSinceTrigger++
				return nil
			}
			if m.patchy.consecutiveSpaces >= 1 {
				m.patchy.consecutiveSpaces = 2
				return m.triggerPatchy()
			}
			m.patchy.consecutiveSpaces = 1
			return nil
		}
		m.patchy.consecutiveSpaces = 0
		if m.patchy.active() {
			m.patchy.charsSinceTrigger += len(msg.Runes)
		}
		return nil

	default:
		m.patchy.consecutiveSpaces = 0
		return nil
	}
}

// renderPatchyOverlay composites Patchy's speech bubble (and fallback sprite when not
// using Kitty Direct Placement) into the bottom-right corner of the main left CLI pane.
// In Kitty mode it also tags rows in Patchy's vertical band with an alternating 0-width
// SGR reset whenever kittyRepaintGen advances, ensuring Bubble Tea repaints underlying
// CLI cells BEFORE Kitty deletes/replaces image 42 (preventing xterm.js/Muxus evicted-
// image gray placeholder boxes during jumps and on dismiss).
func (m *Model) renderPatchyOverlay(leftLines []string, leftW, bodyH int) []string {
	if len(leftLines) == 0 || leftW < patchySpriteCols+4 || bodyH < 8 {
		return leftLines
	}

	mode := m.effectivePatchyRenderMode()
	activeHUD := m.hudOpen && m.layout.ShowHUD
	showPatchy := activeHUD && m.patchy.visible()

	if !showPatchy && !(mode == PatchyRenderKitty && m.patchy.kittyNeedsClear) {
		return leftLines
	}

	out := make([]string, len(leftLines))
	copy(out, leftLines)

	applyKittyBandMarker := func(curTop, curBot int, clearAll bool) []string {
		// In Kitty mode, force Bubble Tea to repaint ONLY cells that Patchy just vacated
		// (or his entire vertical band when hiding) before deleting the old image ID.
		// Leaving overlapping cells untouched avoids blank-frame flicker while overwriting
		// vacated cells avoids xterm.js/Muxus evicted-image gray placeholder boxes.
		if mode != PatchyRenderKitty || m.patchy.kittyRepaintGen == 0 {
			return out
		}
		marker := "\x1b[0m"
		if m.patchy.kittyRepaintGen%2 == 1 {
			marker = "\x1b[m"
		}
		if clearAll {
			bandStart := max(0, bodyH-patchySpriteRows-3)
			for y := bandStart; y < bodyH && y < len(out); y++ {
				out[y] += marker
			}
			return out
		}
		if !m.patchy.kittyHasPrevDY {
			return out
		}
		prevTop := max(0, bodyH-patchySpriteRows+m.patchy.kittyPrevDY)
		prevBot := min(bodyH, bodyH+m.patchy.kittyPrevDY)
		for y := prevTop; y < prevBot && y < len(out); y++ {
			if y >= curTop && y < curBot {
				continue
			}
			out[y] += marker
		}
		return out
	}

	if !showPatchy {
		return applyKittyBandMarker(0, 0, true)
	}

	dy := m.patchy.currentOffsetY()
	spriteStartX := leftW - patchySpriteCols - 1
	if spriteStartX < 0 {
		spriteStartX = 0
	}
	spriteStartY := bodyH - patchySpriteRows + dy
	curTop := max(0, spriteStartY)
	curBot := min(bodyH, spriteStartY+patchySpriteRows)

	// 1. In non-Kitty modes, draw the half-block / ASCII sprite directly into leftLines.
	//    In Kitty mode, the crisp full-resolution PNG is placed via patchyKittyOverlaySeq()
	//    after all body rows are painted.
	if mode != PatchyRenderKitty {
		grid := getPatchyFallbackGrid(mode, m.colorProfile)
		for r := 0; r < len(grid); r++ {
			screenY := spriteStartY + r
			if screenY < 0 || screenY >= bodyH {
				continue
			}
			out[screenY] = overlaySpriteRow(out[screenY], leftW, spriteStartX, grid[r])
		}
	}

	// 2. Composite the Clippy-style chat bubble right above Patchy's head.
	if m.patchy.showBubble() && m.patchy.message != "" {
		bubbleW := min(36, max(22, leftW-4))
		bubbleLines, tailOffset, tailTip := m.renderPatchyBubble(m.patchy.message, bubbleW)
		bubbleStartX := leftW - bubbleW - 1
		if bubbleStartX < 0 {
			bubbleStartX = 0
		}
		bubbleStartY := spriteStartY - (len(bubbleLines) + 1)
		for i, bl := range bubbleLines {
			screenY := bubbleStartY + i
			if screenY < 0 || screenY >= bodyH {
				continue
			}
			out[screenY] = overlayOpaqueSlice(out[screenY], leftW, bubbleStartX, bubbleW, bl)
		}
		tailY := bubbleStartY + len(bubbleLines)
		tailStartX := bubbleStartX + tailOffset
		if tailY >= 0 && tailY < bodyH && tailStartX >= 0 && tailStartX+3 <= leftW {
			out[tailY] = overlayOpaqueSlice(out[tailY], leftW, tailStartX, 3, tailTip)
		}
	}

	return applyKittyBandMarker(curTop, curBot, false)
}

// patchyKittyOverlaySeq returns the zero-width Kitty Graphics Protocol a=T transmit+display
// (and double-buffered old-ID delete) escape sequence for the current frame. It is prepended
// to the final line of View() so Bubble Tea flushes it atomically after all body rows are painted.
func (m *Model) patchyKittyOverlaySeq(lay Layout) string {
	if m.effectivePatchyRenderMode() != PatchyRenderKitty {
		return ""
	}
	if !m.hudOpen || !lay.ShowHUD || !m.patchy.visible() {
		if m.patchy.kittyNeedsClear {
			return kittyDeletePatchyDataSequence()
		}
		return ""
	}
	if lay.LeftW < patchySpriteCols+4 || lay.BodyH < 8 {
		return kittyDeletePatchyDataSequence()
	}

	dy := m.patchy.currentOffsetY()
	spriteStartX := lay.LeftW - patchySpriteCols - 1
	if spriteStartX < 0 {
		spriteStartX = 0
	}
	spriteStartY := lay.BodyH - patchySpriteRows + dy

	topRow := max(0, spriteStartY)
	botRow := min(lay.BodyH, spriteStartY+patchySpriteRows)
	visRows := botRow - topRow
	if visRows <= 0 {
		return kittyDeletePatchyDataSequence()
	}

	curID := m.patchy.kittyCurID
	if curID == 0 {
		curID = patchyKittyImageID1
	}
	txSeq := getKittyPatchySliceSequence(curID, visRows)
	if txSeq == "" {
		return ""
	}

	// Place new double-buffered image ID FIRST, then delete the previous frame's ID so
	// overlapping cells are replaced seamlessly without blank flicker or gray eviction boxes.
	delPrev := ""
	if m.patchy.kittyPrevID != 0 && m.patchy.kittyPrevID != curID {
		delPrev = kittyDeleteImageSequence(m.patchy.kittyPrevID)
	}
	return fmt.Sprintf("\x1b[%d;%dH%s%s\x1b[%d;1H",
		topRow+1,
		spriteStartX+1,
		txSeq,
		delPrev,
		lay.TotalH,
	)
}

func (m *Model) renderPatchyBubble(msg string, boxW int) (boxLines []string, tailOffset int, tailTip string) {
	innerW := max(10, boxW-4)
	wrapped := wrapText(msg, innerW)
	if len(wrapped) == 0 {
		wrapped = []string{truncatePlain(msg, innerW)}
	}
	if len(wrapped) > 8 {
		wrapped = wrapped[:8]
		wrapped[7] = truncatePlain(wrapped[7], innerW)
	}

	borderStyle := m.styles.patchyBorder
	bgStyle := m.styles.patchyBubble

	top := borderStyle.Render("╭" + strings.Repeat("─", boxW-2) + "╮")

	// Position the speech-bubble pointer directly above Patchy's eyes/head.
	tailOffset = boxW - 10
	if tailOffset < 3 {
		tailOffset = boxW / 2
	}
	leftDashes := max(0, tailOffset-1)
	rightDashes := max(0, (boxW-2)-leftDashes-3)
	bottom := borderStyle.Render("╰" + strings.Repeat("─", leftDashes) + "╮ ╭" + strings.Repeat("─", rightDashes) + "╯")
	tailTip = borderStyle.Render("╰─╯")

	sideL := borderStyle.Render("│") + bgStyle.Render(" ")
	sideR := bgStyle.Render(" ") + borderStyle.Render("│")

	lines := make([]string, 0, len(wrapped)+2)
	lines = append(lines, top)
	for _, line := range wrapped {
		lines = append(lines, sideL+bgStyle.Render(padPlainRight(truncatePlain(line, innerW), innerW))+sideR)
	}
	lines = append(lines, bottom)
	return lines, tailOffset, tailTip
}

func overlayOpaqueSlice(baseLine string, totalW, startX, width int, overlay string) string {
	var sb strings.Builder
	if startX > 0 {
		sb.WriteString(ansi.Cut(baseLine, 0, startX))
		sb.WriteString("\x1b[0m")
	}
	sb.WriteString(overlay)
	sb.WriteString("\x1b[0m")
	endX := startX + width
	if endX < totalW {
		sb.WriteString(ansi.Cut(baseLine, endX, totalW))
		sb.WriteString("\x1b[0m")
	}
	return sb.String()
}

func overlaySpriteRow(baseLine string, totalW, startX int, cells []patchyCell) string {
	if len(cells) == 0 {
		return baseLine
	}
	var sb strings.Builder
	cursor := 0

	flushBase := func(to int) {
		if to > cursor {
			sb.WriteString(ansi.Cut(baseLine, cursor, to))
			sb.WriteString("\x1b[0m")
			cursor = to
		}
	}

	for i, cell := range cells {
		col := startX + i
		if col < 0 || col >= totalW {
			continue
		}
		if cell.transparent {
			continue
		}
		flushBase(col)
		sb.WriteString(cell.rendered)
		cursor = col + 1
	}

	flushBase(totalW)
	return sb.String()
}
