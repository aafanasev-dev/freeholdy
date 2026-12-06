package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// runToken is the port of scripts/generate_token.py, with the same arguments and the
// same output. update.sh parses `list` (`awk '$2 == name { print $1 }'`), so the ID and
// Name columns must stay first and second.
func runToken(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("token: expected generate | list | revoke")
	}
	conn, err := db.Open(db.Path(config.S.DataDir))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := db.Prepare(conn, nil); err != nil {
		return err
	}

	switch args[0] {
	case "generate":
		fs := flag.NewFlagSet("token generate", flag.ExitOnError)
		name := fs.String("name", "", "label for this token (required)")
		role := fs.String("role", models.RoleAdmin, "admin (full access) or guest (scoped to --project)")
		var projects multiFlag
		fs.Var(&projects, "project", "project a guest token may act on (repeat for several)")
		fs.Parse(args[1:])
		if *name == "" {
			return fmt.Errorf("token generate: --name is required")
		}
		if *role != models.RoleAdmin && *role != models.RoleGuest && *role != models.RoleNode {
			return fmt.Errorf("token generate: --role must be admin, guest or node")
		}
		if *role == models.RoleNode && len(projects) > 0 {
			fmt.Println("❌  A node token cannot be scoped to projects — drop --project.")
			os.Exit(1)
		}
		if *role == models.RoleGuest && len(projects) == 0 {
			fmt.Println("❌  A guest token must be scoped to a project: pass --project NAME (repeat it for several).")
			os.Exit(1)
		}
		if *role == models.RoleAdmin && len(projects) > 0 {
			fmt.Println("❌  An admin token cannot be scoped to projects — drop --project.")
			os.Exit(1)
		}
		var ids []int64
		for _, p := range projects {
			id, err := models.ProjectIDByName(conn, p)
			if err != nil {
				return err
			}
			if id == 0 {
				fmt.Printf("❌  Project '%s' not found — deploy it first, then scope a guest token to it.\n", p)
				os.Exit(1)
			}
			ids = append(ids, id)
		}
		secret, err := models.NewTokenSecret()
		if err != nil {
			return err
		}
		if _, err := models.CreateToken(conn, *name, models.HashToken(secret), *role, ids); err != nil {
			return err
		}
		scope := *role + " token"
		if len(projects) > 0 {
			scope += " for " + strings.Join(projects, ", ")
		}
		fmt.Printf("\n✅  %s created for '%s'\n", strings.ToUpper(scope[:1])+scope[1:], *name)
		fmt.Printf("\n    %s\n\n", secret)
		fmt.Println("⚠️   Save this token — it will NOT be shown again.")
		fmt.Println()
	case "list":
		tokens, err := models.ListTokens(conn)
		if err != nil {
			return err
		}
		if len(tokens) == 0 {
			fmt.Println("No tokens found.")
			return nil
		}
		fmt.Printf("\n%-5s  %-24s  %-7s  %-28s  %-8s  Created at\n", "ID", "Name", "Role", "Projects", "Active")
		fmt.Println(strings.Repeat("─", 104))
		for _, t := range tokens {
			projects := strings.Join(t.Projects, ",")
			if projects == "" {
				projects = "-"
			}
			active := "no"
			if t.Active {
				active = "yes"
			}
			fmt.Printf("%-5d  %-24s  %-7s  %-28s  %-8s  %s\n", t.ID, t.Name, t.Role, projects, active, pyStr(t.CreatedAt))
		}
		fmt.Println()
	case "revoke":
		fs := flag.NewFlagSet("token revoke", flag.ExitOnError)
		id := fs.Int64("id", 0, "token ID to revoke (required)")
		fs.Parse(args[1:])
		if *id == 0 {
			return fmt.Errorf("token revoke: --id is required")
		}
		t, err := models.GetToken(conn, *id)
		if err != nil {
			return err
		}
		if t == nil {
			fmt.Printf("❌  Token ID %d not found.\n", *id)
			return nil
		}
		if err := models.RevokeToken(conn, *id); err != nil {
			return err
		}
		fmt.Printf("🚫  Token '%s' (ID %d) revoked.\n", t.Name, *id)
	default:
		return fmt.Errorf("token: unknown subcommand %q (generate | list | revoke)", args[0])
	}
	return nil
}

// pyStr renders a timestamp the way Python's str(datetime) does.
func pyStr(t db.Time) string {
	if !t.Valid() {
		return "None"
	}
	if t.Nanosecond()/1000 == 0 {
		return t.UTC().Format("2006-01-02 15:04:05")
	}
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
