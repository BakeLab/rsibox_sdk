package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

var nodeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func enrollCommand(a *app) *cobra.Command {
	var (
		org     string
		reissue bool
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "enroll <NODE_NAME>",
		Short: "Mint a one-time enrollment ticket for a Linux GPU node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if !nodeNameRe.MatchString(name) {
				return errors.New("node name must be 1-63 lowercase letters, digits, '.', '_', or '-', starting with a letter or digit")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			req := gen.CreateNodeEnrollTicketRequest{Name: name}
			if org != "" {
				req.Org = &org
			}
			effProject := a.project
			if effProject == "" {
				effProject = c.Project()
			}
			if effProject != "" {
				req.Project = &effProject
			}
			if reissue {
				req.Reissue = &reissue
			}

			res, err := c.CreateNodeEnrollTicket(cmd.Context(), req)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			snippet, err := enrollmentBootstrap(res.Endpoint, res.EnrollTicket)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "node_id: %s\nname: %s\norganization: %s\nproject: %s\nendpoint: %s\nexpires_at: %s\n",
				res.NodeId, res.Name, res.Organization, res.Project, res.Endpoint,
				time.UnixMilli(res.ExpiresAtMs).UTC().Format(time.RFC3339),
			); err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "\nRun in a root shell on your Linux GPU host (sudo -i):\n%s\n", snippet)
			return err
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&org, "org", "", "Organization slug (defaults to your active organization)")
	fs.BoolVar(&reissue, "reissue", false, "Issue a fresh one-time ticket for an existing node")
	fs.BoolVar(&asJSON, "json", false, "Output enrollment ticket response as JSON")
	return cmd
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// enrollmentBootstrap follows BB's ticket bootstrap protocol; the ticket is
// passed through stdin to curl and the updater, never their process arguments.
func enrollmentBootstrap(endpoint, ticket string) (string, error) {
	if !regexp.MustCompile(`^bbe_[A-Za-z0-9._-]+$`).MatchString(ticket) || len(ticket) > 256 {
		return "", errors.New("enrollment returned an invalid one-time ticket")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(endpoint, "\r\n") {
		return "", errors.New("enrollment returned an invalid control endpoint")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", errors.New("enrollment control endpoint must use https except on loopback hosts")
	}
	endpoint = strings.TrimRight(endpoint, "/")
	tls := "--proto '=https' --proto-redir '=https' --tlsv1.3 "
	if u.Scheme == "http" {
		tls = ""
	}
	return fmt.Sprintf(`(
  set +ax
  set -eu
  umask 077
  tmp=$(mktemp -d) || exit 1
  trap 'rm -rf "$tmp"' EXIT INT TERM
  unset ticket
  ticket=%s
  case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported architecture" >&2; exit 1 ;; esac
  bin="$tmp/bb-node-update"
  printf 'header = "Authorization: Bearer %%s"\n' "$ticket" | curl -q %s-fsSL --config - -o "$bin" %s"$arch"
  chmod 0700 "$bin"
  printf '%%s\n' "$ticket" | "$bin" bootstrap --control-url %s --enroll-ticket-stdin
)`, shellQuote(ticket), tls, shellQuote(endpoint+"/v1/nodes/assets/bootstrap/bb-node-update-linux-"), shellQuote(endpoint)), nil
}

func nodesCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "nodes",
		Short: "Inspect and manage enrolled organization GPU nodes",
	}

	var (
		listOrg  string
		listJSON bool
	)
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List enrolled nodes in your organization",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListEnrolledNodes(cmd.Context(), &rsibox.ListEnrolledNodesOptions{
				Org:     listOrg,
				Project: a.project,
			})
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No nodes enrolled")
				return err
			}
			rows := make([][]string, 0, len(res.Items))
			for _, n := range res.Items {
				status := "offline"
				if n.Online {
					status = "online"
					if n.Draining != nil && *n.Draining {
						status = "draining"
					}
				}
				gpus := "-"
				if len(n.Gpus) > 0 {
					parts := make([]string, 0, len(n.Gpus))
					for _, g := range n.Gpus {
						parts = append(parts, fmt.Sprintf("%sx%d", g.Model, g.Count))
					}
					gpus = strings.Join(parts, ",")
				}
				projects := "-"
				if len(n.Projects) > 0 {
					projects = strings.Join(n.Projects, ",")
				}
				region, revision := "-", "-"
				if n.Region != nil {
					region = *n.Region
				}
				if n.Revision != nil {
					revision = strconv.FormatInt(*n.Revision, 10)
				}
				rows = append(rows, []string{
					n.Name,
					n.NodeId,
					status,
					strconv.Itoa(n.Vcpus),
					formatMiB(n.MemoryMb),
					gpus,
					projects,
					region,
					revision,
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"NAME", "ID", "STATUS", "CPUS", "MEMORY", "GPUS", "PROJECTS", "REGION", "REVISION"}, rows)
		},
	}
	listCmd.Flags().StringVar(&listOrg, "org", "", "Filter by organization slug")
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output enrolled nodes as JSON")

	var (
		unenrollOrg  string
		unenrollJSON bool
	)
	unenrollCmd := &cobra.Command{
		Use:     "unenroll <NODE>",
		Aliases: []string{"remove"},
		Short:   "Unenroll an idle node from your organization",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.UnenrollNode(cmd.Context(), args[0], unenrollOrg)
			if err != nil {
				return err
			}
			if unenrollJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Unenrolled node %s (%s)\n", res.Name, res.Status)
			return err
		},
	}
	unenrollCmd.Flags().StringVar(&unenrollOrg, "org", "", "Organization slug")
	unenrollCmd.Flags().BoolVar(&unenrollJSON, "json", false, "Output response as JSON")

	var (
		projOrg      string
		projRegion   string
		projRevision string
		projJSON     bool
	)
	projectsCmd := &cobra.Command{
		Use:   "projects <NODE> <PROJECT...>",
		Short: "Replace project access for an enrolled node at the specified or current revision",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("region") && projRegion == "" {
				return errors.New("--region must not be empty")
			}
			opts := rsibox.SetNodeProjectsOptions{Org: projOrg, Region: projRegion}
			node := args[0]
			if cmd.Flags().Changed("revision") {
				revision, err := strconv.ParseInt(projRevision, 10, 64)
				if err != nil {
					return errors.New("--revision must be a non-negative decimal integer")
				}
				opts.Revision = &revision
			} else {
				list, err := c.ListEnrolledNodes(cmd.Context(), &rsibox.ListEnrolledNodesOptions{Org: projOrg})
				if err != nil {
					return err
				}
				current, err := nodeForProjectAccess(list.Items, node, projRegion)
				if err != nil {
					return err
				}
				node, opts.Revision = current.NodeId, current.Revision
				if current.Region != nil {
					opts.Region = *current.Region
				}
			}
			res, err := c.SetNodeProjectsWithOptions(cmd.Context(), node, args[1:], opts)
			if err != nil {
				var apiErr *rsibox.APIError
				if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
					if apiErr.Code == "ambiguous_node" {
						return fmt.Errorf("%w\nSpecify --region or a unique node ID", err)
					}
					return fmt.Errorf("%w\nReview access with '%s nodes list' and use --revision for the reviewed version", err, cmd.Root().Name())
				}
				return err
			}
			if projJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", res.NodeId, strings.Join(res.Projects, ","))
			return err
		},
	}
	projectsCmd.Flags().StringVar(&projOrg, "org", "", "Organization slug")
	projectsCmd.Flags().StringVar(&projRegion, "region", "", "Region from nodes list")
	projectsCmd.Flags().StringVar(&projRevision, "revision", "", "Expected revision from nodes list (defaults to a fresh lookup)")
	projectsCmd.Flags().BoolVar(&projJSON, "json", false, "Output response as JSON")

	root.AddCommand(listCmd, unenrollCmd, projectsCmd)
	return root
}

func nodeForProjectAccess(nodes []gen.EnrolledNode, node, region string) (*gen.EnrolledNode, error) {
	var match *gen.EnrolledNode
	for i := range nodes {
		n := &nodes[i]
		if n.NodeId != node && n.Name != node {
			continue
		}
		if region != "" && (n.Region == nil || *n.Region != region) {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple nodes match %q. Specify --region or a unique node ID", node)
		}
		match = n
	}
	if match == nil {
		return nil, fmt.Errorf("no enrolled node matches %q in the selected scope", node)
	}
	if match.NodeId == "" || match.Revision == nil {
		return nil, fmt.Errorf("node %q has no ID or access revision. Cannot safely replace project access", node)
	}
	return match, nil
}
