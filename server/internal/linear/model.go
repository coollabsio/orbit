// Package linear is the Linear import: linear/ (client, model, scan, import) and its routes.
package linear

import (
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// Tolerant models of the Linear GraphQL objects the importer reads, with the field selections that
// fetch them. Every optional field defaults, so a node with fields the key cannot see still decodes. Issues are
// stored in linear_import_items.data_json in this shape (the JSON field names of Linear, nulls written out).

// Connection is a Relay connection page. After Client.IssuePage the nested connections of an issue hold every
// node and PageInfo.HasNextPage is false.
type Connection[T any] struct {
	Nodes    []T      `json:"nodes"`
	PageInfo PageInfo `json:"pageInfo"`
}

// nodes is Nodes, never nil (an empty list encodes as []).
func (c Connection[T]) withNodes() Connection[T] {
	if c.Nodes == nil {
		c.Nodes = []T{}
	}
	return c
}

type PageInfo struct {
	HasNextPage bool    `json:"hasNextPage"`
	EndCursor   *string `json:"endCursor"`
}

// IDRef is an object reached only for its id.
type IDRef struct {
	ID string `json:"id"`
}

// NameRef is an object reached only for its name (project, label group, bot).
type NameRef struct {
	Name *string `json:"name"`
}

type User struct {
	ID          string  `json:"id"`
	Name        *string `json:"name"`
	DisplayName *string `json:"displayName"`
	Email       *string `json:"email"`
}

const userFields = "id name displayName email"

type Organization struct {
	Name   *string `json:"name"`
	URLKey *string `json:"urlKey"`
}

type LinearTeam struct {
	ID         string  `json:"id"`
	Key        *string `json:"key"`
	Name       *string `json:"name"`
	ArchivedAt *string `json:"archivedAt"`
	// IssueCount includes archived issues.
	IssueCount uint64 `json:"issueCount"`
}

const teamFields = "id key name archivedAt issueCount(includeArchived: true)"

// WorkflowState is a workflow state. Kind is triage, backlog, unstarted, started, completed or canceled.
type WorkflowState struct {
	ID       string  `json:"id"`
	Name     *string `json:"name"`
	Kind     *string `json:"type"`
	Position float64 `json:"position"`
	Color    *string `json:"color"`
}

const stateFields = "id name type position color"

type Label struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
	// Parent is the label group, for a label inside one.
	Parent *NameRef `json:"parent"`
}

const labelFields = "id name parent { name }"

// Relation is a relation from the issue that lists it: blocks (the issue blocks RelatedIssue), duplicate (the
// issue duplicates it), related or similar.
type Relation struct {
	ID           string  `json:"id"`
	Kind         *string `json:"type"`
	RelatedIssue *IDRef  `json:"relatedIssue"`
}

const relationFields = "id type relatedIssue { id }"

// Attachment is a link attached to an issue (GitHub pull request, Slack thread, URL).
type Attachment struct {
	ID    string  `json:"id"`
	Title *string `json:"title"`
	URL   *string `json:"url"`
}

const attachmentFields = "id title url"

type Comment struct {
	ID string `json:"id"`
	// Body is markdown.
	Body         *string  `json:"body"`
	CreatedAt    *string  `json:"createdAt"`
	User         *User    `json:"user"`
	BotActor     *NameRef `json:"botActor"`
	ExternalUser *NameRef `json:"externalUser"`
	// Parent is the comment this one replies to.
	Parent *IDRef `json:"parent"`
}

// Author is who wrote it, as Linear shows it.
func (c Comment) Author() string {
	var name *string
	if c.User != nil {
		name = c.User.DisplayName
		if name == nil {
			name = c.User.Name
		}
	}
	if name == nil && c.BotActor != nil {
		name = c.BotActor.Name
	}
	if name == nil && c.ExternalUser != nil {
		name = c.ExternalUser.Name
	}
	if name == nil || taskimport.TrimSpace(*name) == "" {
		return "Linear user"
	}
	return *name
}

const commentFields = "id body createdAt user { id name displayName email } " +
	"botActor { name } externalUser { name } parent { id }"

type IssueRef struct {
	ID         string  `json:"id"`
	Identifier *string `json:"identifier"`
}

// Cycle is a team's cycle. Issues stored by an older version have only number and name.
type Cycle struct {
	ID       *string      `json:"id"`
	Number   *jsonx.Float `json:"number"`
	Name     *string      `json:"name"`
	StartsAt *string      `json:"startsAt"`
	EndsAt   *string      `json:"endsAt"`
}

// ProjectMilestone is a milestone of a Linear project (which can span teams).
type ProjectMilestone struct {
	ID   *string `json:"id"`
	Name *string `json:"name"`
	// Description is markdown.
	Description *string `json:"description"`
	// TargetDate is YYYY-MM-DD.
	TargetDate *string  `json:"targetDate"`
	Project    *NameRef `json:"project"`
}

type Issue struct {
	ID         string  `json:"id"`
	Identifier *string `json:"identifier"`
	Title      *string `json:"title"`
	// Description is markdown.
	Description *string `json:"description"`
	// Priority: 0 none, 1 urgent, 2 high, 3 medium, 4 low.
	Priority jsonx.Float `json:"priority"`
	URL      *string     `json:"url"`
	// DueDate is YYYY-MM-DD.
	DueDate          *string                `json:"dueDate"`
	CompletedAt      *string                `json:"completedAt"`
	CanceledAt       *string                `json:"canceledAt"`
	CreatedAt        *string                `json:"createdAt"`
	ArchivedAt       *string                `json:"archivedAt"`
	Estimate         *jsonx.Float           `json:"estimate"`
	SLABreachesAt    *string                `json:"slaBreachesAt"`
	Trashed          *bool                  `json:"trashed"`
	State            *IDRef                 `json:"state"`
	Assignee         *User                  `json:"assignee"`
	Parent           *IssueRef              `json:"parent"`
	Project          *NameRef               `json:"project"`
	Cycle            *Cycle                 `json:"cycle"`
	ProjectMilestone *ProjectMilestone      `json:"projectMilestone"`
	Labels           Connection[Label]      `json:"labels"`
	Relations        Connection[Relation]   `json:"relations"`
	Attachments      Connection[Attachment] `json:"attachments"`
	Comments         Connection[Comment]    `json:"comments"`
}

// stored is the issue as data_json stores it: empty connections as [].
func (i Issue) stored() Issue {
	i.Labels = i.Labels.withNodes()
	i.Relations = i.Relations.withNodes()
	i.Attachments = i.Attachments.withNodes()
	i.Comments = i.Comments.withNodes()
	return i
}

// Nested page sizes of an issue list. With 25 issues a page the query costs about 5,000 of Linear's 10,000
// complexity points per query; issues with more nested nodes get follow-up queries.
const (
	issuePage   = 25
	nestedPage  = 20
	commentPage = 10
	// followUpPage is the page size of follow-up queries for one issue's nested connection.
	followUpPage = 50
)

// issueFields is everything Issue reads.
func issueFields() string {
	page := "pageInfo { hasNextPage endCursor }"
	return strings.Join([]string{
		"id identifier title description priority url dueDate completedAt canceledAt createdAt",
		"archivedAt estimate slaBreachesAt trashed state { id } assignee { " + userFields + " }",
		"parent { id identifier } project { name } cycle { id number name startsAt endsAt }",
		"projectMilestone { id name description targetDate project { name } }",
		fmt.Sprintf("labels(first: %d) { nodes { %s } %s }", nestedPage, labelFields, page),
		fmt.Sprintf("relations(first: %d) { nodes { %s } %s }", nestedPage, relationFields, page),
		fmt.Sprintf("attachments(first: %d) { nodes { %s } %s }", nestedPage, attachmentFields, page),
		fmt.Sprintf("comments(first: %d) { nodes { %s } %s }", commentPage, commentFields, page),
	}, " ")
}
