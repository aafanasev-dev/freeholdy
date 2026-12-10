package api

// Plugin commands (/cmd.sh): list what a project's containers offer and run one command.
// Admin only — commands create users and hand out credentials. See core/plugincmd.go and
// plugins/CMD_SH.md for the contract.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

var commandsTag = []string{"commands"}

func (s *Server) registerCommands() {
	reg(s, http.MethodGet, "/projects/{project_name}/commands", "list_commands_projects__project_name__commands_get",
		"List the /cmd.sh commands the project's containers offer (admin only)", commandsTag, s.listCommands)
	reg(s, http.MethodPost, "/projects/{project_name}/commands/{command}", "run_command_projects__project_name__commands__command__post",
		"Run one /cmd.sh command in the project's container (admin only)", commandsTag, s.runCommand)
}

// CommandService is one container that carries the freeholdy.cmd label.
type CommandService struct {
	Service      string                `json:"service" doc:"Compose service name; \"\" for a dockerfile project."`
	Container    string                `json:"container"`
	Status       string                `json:"status" doc:"The container's state; commands run only while it is running."`
	Capabilities *core.CmdCapabilities `json:"capabilities"`
	Error        *string               `json:"error"`
}

// CommandsResponse is GET /projects/{name}/commands.
type CommandsResponse struct {
	Project  string           `json:"project"`
	Services []CommandService `json:"services"`
}

type runCommandBody struct {
	Service *string        `json:"service,omitempty" doc:"Compose service; may be omitted when only one container offers commands."`
	Params  map[string]any `json:"params,omitempty" doc:"Parameter values by name, as the command declares them."`
}

type runCommandIn struct {
	ProjectName string          `path:"project_name"`
	Command     string          `path:"command"`
	Body        *runCommandBody `required:"false"`
}

// cmdErr maps a transport failure to the 503 a node outage gets everywhere else.
func cmdErr(err error) error {
	if errors.Is(err, host.ErrUnreachable) {
		return Err(http.StatusInternalServerError, err.Error())
	}
	return err
}

func (s *Server) listCommands(ctx context.Context, in *projectPath) (*body[CommandsResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	targets, err := core.CmdTargets(p)
	if err != nil {
		return nil, err
	}
	h := core.HostFor(p)
	out := CommandsResponse{Project: p.Name, Services: []CommandService{}}
	for _, t := range targets {
		st, labelled := core.CmdState(h, t.Container)
		if !labelled {
			continue
		}
		cs := CommandService{Service: t.Service, Container: t.Container, Status: st}
		if st == "running" {
			caps, err := core.Capabilities(h, t.Container)
			if err != nil {
				if errors.Is(err, host.ErrUnreachable) {
					return nil, cmdErr(err)
				}
				cs.Error = ptr(err.Error())
			} else {
				cs.Capabilities = caps
			}
		} else {
			cs.Error = ptr(fmt.Sprintf("the container is %s — start the project to use its commands", st))
		}
		out.Services = append(out.Services, cs)
	}
	return ok(out)
}

// commandTarget resolves which container runs the command: the named service, or the
// only labelled container when none is named.
func (s *Server) commandTarget(p *models.Project, service *string) (core.CmdTarget, error) {
	targets, err := core.CmdTargets(p)
	if err != nil {
		return core.CmdTarget{}, err
	}
	h := core.HostFor(p)
	if service != nil && *service != "" {
		for _, t := range targets {
			if t.Service != *service {
				continue
			}
			st, labelled := core.CmdState(h, t.Container)
			if !labelled {
				return t, Err(http.StatusNotFound, fmt.Sprintf("Service '%s' offers no commands", *service))
			}
			if st != "running" {
				return t, Err(http.StatusConflict, fmt.Sprintf("Service '%s' is %s — start the project first", *service, st))
			}
			return t, nil
		}
		return core.CmdTarget{}, Err(http.StatusNotFound, fmt.Sprintf("Service '%s' not found in project '%s'", *service, p.Name))
	}
	var found []core.CmdTarget
	var states []string
	for _, t := range targets {
		if st, labelled := core.CmdState(h, t.Container); labelled {
			found = append(found, t)
			states = append(states, st)
		}
	}
	switch len(found) {
	case 0:
		return core.CmdTarget{}, Err(http.StatusNotFound, fmt.Sprintf("Project '%s' offers no commands", p.Name))
	case 1:
		if states[0] != "running" {
			return found[0], Err(http.StatusConflict, fmt.Sprintf("The container is %s — start the project first", states[0]))
		}
		return found[0], nil
	}
	return core.CmdTarget{}, Err(http.StatusBadRequest, "Several services offer commands — name one in 'service'")
}

func (s *Server) runCommand(ctx context.Context, in *runCommandIn) (*body[core.CmdResult], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	b := in.Body
	if b == nil {
		b = &runCommandBody{}
	}
	t, err := s.commandTarget(p, b.Service)
	if err != nil {
		return nil, err
	}
	h := core.HostFor(p)
	caps, err := core.Capabilities(h, t.Container)
	if err != nil {
		if errors.Is(err, host.ErrUnreachable) {
			return nil, cmdErr(err)
		}
		return nil, Err(http.StatusBadGateway, err.Error())
	}
	spec := caps.Find(in.Command)
	if spec == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Command '%s' is not offered by %s", in.Command, t.Container))
	}
	res, err := core.RunCmd(h, t.Container, spec, b.Params)
	if err != nil {
		var pe *core.CmdParamError
		if errors.As(err, &pe) {
			return nil, Err(http.StatusBadRequest, pe.Msg)
		}
		return nil, cmdErr(err)
	}
	return ok(*res)
}
