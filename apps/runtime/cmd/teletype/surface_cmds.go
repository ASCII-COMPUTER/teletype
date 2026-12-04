package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"rsc.io/qr"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
)

func surfaceClient() teletypev1connect.SurfaceServiceClient {
	return teletypev1connect.NewSurfaceServiceClient(httpClient, apiAddr())
}

// runPair prints a pairing code for a phone or other device, as a QR code too when
// stdout is a terminal.
func runPair(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return errors.New("usage: teletype pair")
	}
	res, err := surfaceClient().CreatePairing(ctx, connect.NewRequest(&teletypev1.CreatePairingRequest{}))
	if err != nil {
		return err
	}
	code := res.Msg.GetCode()
	fmt.Fprintf(os.Stderr, "Scan this with the TELETYPE app, or paste the code into it (single use, expires %s):\n\n",
		res.Msg.GetExpiresAt().AsTime().Local().Format(time.TimeOnly))
	if colorOK() {
		if err := printQR(os.Stdout, code); err != nil {
			return err
		}
		fmt.Println()
	}
	fmt.Println(code)
	return nil
}

// printQR draws a QR code with ANSI colors, two modules per character cell (upper half
// block, foreground on top), dark on light whatever the terminal's own colors.
func printQR(w io.Writer, text string) error {
	c, err := qr.Encode(text, qr.L)
	if err != nil {
		return err
	}
	const quiet = 2
	dark := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return x >= 0 && y >= 0 && x < c.Size && y < c.Size && c.Black(x, y)
	}
	n := c.Size + 2*quiet
	var b strings.Builder
	for y := 0; y < n; y += 2 {
		for x := 0; x < n; x++ {
			fg, bg := 37, 47 // white, white
			if dark(x, y) {
				fg = 30
			}
			if dark(x, y+1) { // false past the last row
				bg = 40
			}
			fmt.Fprintf(&b, "\x1b[%d;%dm▀", fg, bg)
		}
		b.WriteString("\x1b[0m\n")
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// runDevices lists paired devices, or unpairs one: teletype devices [rm ID].
func runDevices(ctx context.Context, args []string) error {
	switch {
	case len(args) == 0 || len(args) == 1 && args[0] == "ls":
		return listDevices(ctx)
	case len(args) == 2 && args[0] == "rm":
		return removeDevice(ctx, args[1])
	default:
		return errors.New("usage: teletype devices [ls | rm ID]")
	}
}

func listDevices(ctx context.Context) error {
	res, err := surfaceClient().ListSurfaces(ctx, connect.NewRequest(&teletypev1.ListSurfacesRequest{}))
	if err != nil {
		return err
	}
	if len(res.Msg.GetSurfaces()) == 0 {
		fmt.Fprintln(os.Stderr, "No devices paired. Pair one with: teletype pair")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tPLATFORM\tPUSH\tPAIRED")
	for _, s := range res.Msg.GetSurfaces() {
		push := "-"
		if s.GetPush() {
			push = "on"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.GetId()[:12], s.GetName(), s.GetPlatform(), push, s.GetPairedAt().AsTime().Local().Format(time.DateTime))
	}
	return tw.Flush()
}

// removeDevice unpairs the device whose ID starts with prefix.
func removeDevice(ctx context.Context, prefix string) error {
	res, err := surfaceClient().ListSurfaces(ctx, connect.NewRequest(&teletypev1.ListSurfacesRequest{}))
	if err != nil {
		return err
	}
	var match *teletypev1.Surface
	for _, s := range res.Msg.GetSurfaces() {
		if strings.HasPrefix(s.GetId(), strings.ToLower(prefix)) {
			if match != nil {
				return fmt.Errorf("%q matches more than one device; give more of the ID", prefix)
			}
			match = s
		}
	}
	if match == nil {
		return fmt.Errorf("no paired device with an ID starting %q", prefix)
	}
	if _, err := surfaceClient().RevokeSurface(ctx, connect.NewRequest(&teletypev1.RevokeSurfaceRequest{Id: match.GetId()})); err != nil {
		return err
	}
	fmt.Printf("unpaired %s (%s); it can't pair again with the same key\n", match.GetName(), match.GetId()[:12])
	return nil
}
