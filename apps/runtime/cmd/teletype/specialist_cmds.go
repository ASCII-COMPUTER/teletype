package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

const specialistUsage = `usage:
  teletype specialist ls                 list specialists and where they can run
  teletype specialist show ID            print a definition as JSON (the format put takes)
  teletype specialist put FILE|-         create or replace a specialist from JSON
  teletype specialist rm ID              delete a specialist
  teletype specialist memory [ID]        show a specialist's memory (no ID: the general agent's)`

func specToProto(s specialist.Spec) *teletypev1.Specialist {
	return &teletypev1.Specialist{
		Id: s.ID, Name: s.Name, Description: s.Description, Instructions: s.Instructions,
		Model: s.Model, Tools: s.Tools, Requires: s.Requires, Node: s.Node,
		Policy: &teletypev1.SpecialistPolicy{Allow: s.Policy.Allow, Ask: s.Policy.Ask, Deny: s.Policy.Deny},
	}
}

func specFromProto(p *teletypev1.Specialist) specialist.Spec {
	return specialist.Spec{
		ID: p.GetId(), Name: p.GetName(), Description: p.GetDescription(), Instructions: p.GetInstructions(),
		Model: p.GetModel(), Tools: p.GetTools(), Requires: p.GetRequires(), Node: p.GetNode(),
		Policy: policy.Rules{Allow: p.GetPolicy().GetAllow(), Ask: p.GetPolicy().GetAsk(), Deny: p.GetPolicy().GetDeny()},
	}
}

func findSpecialist(ctx context.Context, id string) (*teletypev1.Specialist, error) {
	res, err := agentClient().ListSpecialists(ctx, connect.NewRequest(&teletypev1.ListSpecialistsRequest{}))
	if err != nil {
		return nil, err
	}
	id = strings.TrimPrefix(id, "@")
	for _, s := range res.Msg.GetSpecialists() {
		if s.GetId() == id {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no specialist @%s", id)
}

func runSpecialist(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(specialistUsage)
	}
	c := agentClient()
	switch sub, rest := args[0], args[1:]; sub {
	case "ls", "list":
		res, err := c.ListSpecialists(ctx, connect.NewRequest(&teletypev1.ListSpecialistsRequest{}))
		if err != nil {
			return err
		}
		if len(res.Msg.GetSpecialists()) == 0 {
			fmt.Println("No specialists yet. Create one with `teletype specialist put FILE` (see `teletype specialist show` for the format).")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tMODEL\tRUNS ON\tDESCRIPTION")
		for _, s := range res.Msg.GetSpecialists() {
			model := s.GetModel()
			if model == "" {
				model = "(default)"
			}
			where := strings.Join(s.GetRunsOn(), ", ")
			if where == "" {
				where = "nowhere yet"
			}
			if !s.GetRunsHere() {
				where += " (not here: " + s.GetPlacementNote() + ")"
			}
			desc := s.GetDescription()
			if len(desc) > 60 {
				desc = desc[:57] + "…"
			}
			fmt.Fprintf(tw, "@%s\t%s\t%s\t%s\t%s\n", s.GetId(), s.GetName(), model, where, desc)
		}
		return tw.Flush()

	case "show":
		if len(rest) != 1 {
			return errors.New("usage: teletype specialist show ID")
		}
		s, err := findSpecialist(ctx, rest[0])
		if err != nil {
			return err
		}
		out, err := json.MarshalIndent(specFromProto(s), "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil

	case "put":
		fs := flag.NewFlagSet("specialist put", flag.ExitOnError)
		_ = fs.Parse(rest)
		if fs.NArg() != 1 {
			return errors.New("usage: teletype specialist put FILE|-   (JSON: id, name, description, instructions, model, tools, requires, node, policy)")
		}
		var data []byte
		var err error
		if fs.Arg(0) == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(fs.Arg(0))
		}
		if err != nil {
			return err
		}
		var spec specialist.Spec
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&spec); err != nil {
			return fmt.Errorf("reading the definition: %w", err)
		}
		res, err := c.PutSpecialist(ctx, connect.NewRequest(&teletypev1.PutSpecialistRequest{Specialist: specToProto(spec)}))
		if err != nil {
			return err
		}
		s := res.Msg.GetSpecialist()
		fmt.Printf("Saved @%s.", s.GetId())
		if !s.GetRunsHere() {
			fmt.Printf(" It can't run on this node (%s).", s.GetPlacementNote())
		}
		fmt.Println()
		return nil

	case "rm", "delete":
		if len(rest) != 1 {
			return errors.New("usage: teletype specialist rm ID")
		}
		id := strings.TrimPrefix(rest[0], "@")
		if _, err := c.DeleteSpecialist(ctx, connect.NewRequest(&teletypev1.DeleteSpecialistRequest{Id: id})); err != nil {
			return err
		}
		fmt.Printf("Deleted @%s.\n", id)
		return nil

	case "memory":
		id := ""
		if len(rest) > 0 {
			id = strings.TrimPrefix(rest[0], "@")
		}
		res, err := c.ListMemories(ctx, connect.NewRequest(&teletypev1.ListMemoriesRequest{Specialist: id, Limit: 100}))
		if err != nil {
			return err
		}
		if len(res.Msg.GetMemories()) == 0 {
			fmt.Println("No memories yet.")
			return nil
		}
		for _, m := range res.Msg.GetMemories() {
			fmt.Printf("%s  %s\n", m.GetTime().AsTime().Local().Format("2006-01-02 15:04"), strings.ReplaceAll(m.GetText(), "\n", "\n                  "))
		}
		return nil
	}
	return errors.New(specialistUsage)
}
