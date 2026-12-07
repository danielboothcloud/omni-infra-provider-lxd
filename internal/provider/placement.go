package provider

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/units"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.uber.org/zap"
)

const (
	configLimitsMemory = "limits.memory"
	// defaultVMMemory is LXD's QEMUDefaultMemSize, the RAM of a VM without limits.memory.
	defaultVMMemory int64 = 1 << 30
	mib             int64 = 1 << 20

	memberStatusOnline = "Online"
	schedulerConfigKey = "scheduler.instance"
)

// memberMemory is a placement candidate and its RAM in bytes, as LXD reports it.
type memberMemory struct {
	Name  string
	Total int64
}

// memberBudget is the memory account of one candidate member.
type memberBudget struct {
	Name   string
	Total  int64
	Limits int64
	// Free is Total - reserve - Limits. It is negative on an overcommitted member.
	Free int64
	// Unknown is why the limits could not be summed. Such a member is never chosen.
	Unknown string
}

// placementPlan is the result of planPlacement.
type placementPlan struct {
	// Budgets are in candidate order.
	Budgets []memberBudget
	// Member is the chosen member, or "" when no member has room.
	Member string
	// Defaulted are the instances without limits.memory, as project/name.
	Defaulted []string
}

// planPlacement picks the candidate with the most free budget, if request fits there.
// It counts every instance on a candidate, in every project and in every state.
func planPlacement(members []memberMemory, instances []api.Instance, reserve, request int64) placementPlan {
	plan := placementPlan{Budgets: make([]memberBudget, len(members))}
	index := make(map[string]int, len(members))

	for i, m := range members {
		plan.Budgets[i] = memberBudget{Name: m.Name, Total: m.Total}
		index[m.Name] = i
	}

	for i := range instances {
		inst := &instances[i]

		pos, ok := index[inst.Location]
		if !ok {
			continue
		}

		budget := &plan.Budgets[pos]

		// LXD lists an instance it cannot read from its member as Error with no config.
		if inst.StatusCode == api.Error && len(inst.ExpandedConfig) == 0 {
			budget.Unknown = fmt.Sprintf("cannot read instance %s/%s", inst.Project, inst.Name)

			continue
		}

		value := inst.ExpandedConfig[configLimitsMemory]
		if value == "" {
			plan.Defaulted = append(plan.Defaulted, inst.Project+"/"+inst.Name)
			budget.Limits += defaultVMMemory

			continue
		}

		limit, err := parseMemoryLimit(value, budget.Total)
		if err != nil {
			budget.Unknown = fmt.Sprintf("instance %s/%s: %v", inst.Project, inst.Name, err)

			continue
		}

		budget.Limits += limit
	}

	best := -1

	for i := range plan.Budgets {
		budget := &plan.Budgets[i]
		budget.Free = budget.Total - reserve - budget.Limits

		if budget.Unknown == "" && (best < 0 || budget.Free > plan.Budgets[best].Free) {
			best = i
		}
	}

	if best >= 0 && plan.Budgets[best].Free >= request {
		plan.Member = plan.Budgets[best].Name
	}

	return plan
}

// parseMemoryLimit reads limits.memory the way LXD does for a VM, where a percentage
// is of the host's RAM.
func parseMemoryLimit(value string, hostTotal int64) (int64, error) {
	if percent, ok := strings.CutSuffix(value, "%"); ok {
		n, err := strconv.ParseInt(percent, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid %s %q", configLimitsMemory, value)
		}

		return hostTotal / 100 * n, nil
	}

	limit, err := units.ParseByteSizeString(value)
	if err != nil || limit < 0 {
		return 0, fmt.Errorf("invalid %s %q", configLimitsMemory, value)
	}

	return limit, nil
}

// autoCandidates returns the members LXD's scheduler could pick for target "" or
// "@group", sorted by name.
func autoCandidates(members []api.ClusterMember, target string) []string {
	group, hasGroup := strings.CutPrefix(target, "@")

	var names []string

	for _, m := range members {
		if m.Status != memberStatusOnline {
			continue
		}

		switch scheduler := m.Config[schedulerConfigKey]; {
		case scheduler == "manual":
			continue
		case hasGroup && !slices.Contains(m.Groups, group):
			continue
		case !hasGroup && scheduler == "group":
			continue
		}

		names = append(names, m.ServerName)
	}

	slices.Sort(names)

	return names
}

// placementTarget returns the target for CreateInstance. With a reserve it chooses or
// checks a member, and it returns a retry error when no member has room.
//
// The caller holds placementMu until the create finishes, so the next request sees it.
func (p *Provisioner) placementTarget(ctx context.Context, logger *zap.Logger, data Data) (string, error) {
	if p.memoryReserve == 0 {
		return data.Target, nil
	}

	if data.MemoryMiB > uint64(math.MaxInt64/mib) {
		return "", fmt.Errorf("memory %d MiB is too large", data.MemoryMiB)
	}

	request := int64(data.MemoryMiB) * mib

	names, err := p.candidateNames(ctx, data.Target)
	if err != nil {
		return "", err
	}

	members := make([]memberMemory, 0, len(names))

	for _, name := range names {
		resources, resErr := p.lxd.GetMemberResources(ctx, name)
		if resErr != nil {
			return "", provision.NewRetryErrorf(p.intervals.retry, "read memory of member %s: %w", name, resErr)
		}

		if resources.Memory.Total > math.MaxInt64 {
			return "", fmt.Errorf("member %s reports %d bytes of memory", name, resources.Memory.Total)
		}

		members = append(members, memberMemory{Name: name, Total: int64(resources.Memory.Total)})
	}

	// Stopped VMs and other projects count: a stopped VM claims its memory when it starts.
	instances, err := p.lxd.ListAllInstances(ctx)
	if err != nil {
		return "", provision.NewRetryErrorf(p.intervals.retry, "list instances for placement: %w", err)
	}

	plan := planPlacement(members, instances, p.memoryReserve, request)

	for _, name := range plan.Defaulted {
		logger.Warn("instance has no limits.memory, counting LXD's 1GiB default", zap.String("instance", name))
	}

	if plan.Member == "" {
		where := "no cluster member has room"
		if isMemberTarget(data.Target) {
			where = "target member " + data.Target + " has no room"
		}

		return "", provision.NewRetryErrorf(p.intervals.retry, "%s for %s with a %s memory reserve (%s); free memory or change the machine class",
			where, formatGiB(request), formatGiB(p.memoryReserve), describeBudgets(plan.Budgets))
	}

	logger.Info("placed instance by memory budget",
		zap.String("member", plan.Member),
		zap.String("request", formatGiB(request)),
		zap.String("budgets", describeBudgets(plan.Budgets)),
	)

	return plan.Member, nil
}

// candidateNames returns the members to check: the target member alone, or the members
// LXD's scheduler could pick.
func (p *Provisioner) candidateNames(ctx context.Context, target string) ([]string, error) {
	if isMemberTarget(target) {
		return []string{target}, nil
	}

	members, err := p.lxd.ListClusterMembers(ctx)
	if err != nil {
		return nil, provision.NewRetryErrorf(p.intervals.retry, "list cluster members for placement (the memory reserve needs a clustered LXD): %w", err)
	}

	names := autoCandidates(members, target)
	if len(names) == 0 {
		return nil, provision.NewRetryErrorf(p.intervals.retry, "no online cluster member can take instances for target %q", target)
	}

	return names, nil
}

// isMemberTarget reports whether target names one member, not "@group" or nothing.
func isMemberTarget(target string) bool {
	return target != "" && !strings.HasPrefix(target, "@")
}

func describeBudgets(budgets []memberBudget) string {
	parts := make([]string, 0, len(budgets))

	for _, b := range budgets {
		if b.Unknown != "" {
			parts = append(parts, fmt.Sprintf("%s: unknown, %s", b.Name, b.Unknown))

			continue
		}

		parts = append(parts, fmt.Sprintf("%s: %s free of %s RAM, %s in limits", b.Name, formatGiB(b.Free), formatGiB(b.Total), formatGiB(b.Limits)))
	}

	return strings.Join(parts, "; ")
}

func formatGiB(bytes int64) string {
	return strconv.FormatFloat(float64(bytes)/float64(1<<30), 'f', 1, 64) + "GiB"
}
