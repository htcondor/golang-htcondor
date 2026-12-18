package scim

// The discovery documents (RFC 7643 sections 5-7, RFC 7644 section 4). They
// claim the subset this server serves and no more, so a conformance tool
// reading them tests what is claimed.

// DefaultDocumentationURI describes the subset: the filter attributes and
// operators, and the constraint extension.
const DefaultDocumentationURI = "https://github.com/htcondor/golang-htcondor/blob/main/docs/operator/scim.md"

func (h *Handler) serviceProviderConfig() map[string]any {
	return map[string]any{
		"schemas":          []any{SchemaServiceProviderConfig},
		"documentationUri": h.docURI,
		"patch":            map[string]any{"supported": true},
		"bulk":             map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":           map[string]any{"supported": true, "maxResults": h.maxResults},
		"changePassword":   map[string]any{"supported": false},
		"sort":             map[string]any{"supported": false},
		"etag":             map[string]any{"supported": true},
		"authenticationSchemes": []any{map[string]any{
			"type":        "oauthbearertoken",
			"name":        "OAuth Bearer Token",
			"description": "An administrator's API key or OAuth2 access token holding scim:read or scim:write, sent as Authorization: Bearer.",
			"specUri":     "https://www.rfc-editor.org/rfc/rfc6750",
			"primary":     true,
		}},
		"meta": map[string]any{
			"resourceType": "ServiceProviderConfig",
			"location":     h.url("ServiceProviderConfig"),
		},
	}
}

func (h *Handler) resourceType(name string) map[string]any {
	switch name {
	case "User":
		return map[string]any{
			"schemas":     []any{SchemaResourceType},
			"id":          "User",
			"name":        "User",
			"endpoint":    "/Users",
			"description": "An access point account: the schedd's owner record",
			"schema":      SchemaUser,
			"schemaExtensions": []any{map[string]any{
				"schema": SchemaUserExtension, "required": false,
			}},
			"meta": map[string]any{"resourceType": "ResourceType", "location": h.url("ResourceTypes/User")},
		}
	case "Group":
		return map[string]any{
			"schemas":     []any{SchemaResourceType},
			"id":          "Group",
			"name":        "Group",
			"endpoint":    "/Groups",
			"description": "A project: the placementd project and the schedd project record of the same name",
			"schema":      SchemaGroup,
			"schemaExtensions": []any{map[string]any{
				"schema": SchemaGroupExtension, "required": false,
			}},
			"meta": map[string]any{"resourceType": "ResourceType", "location": h.url("ResourceTypes/Group")},
		}
	}
	return nil
}

// schemaAttr builds one attribute definition.
func schemaAttr(name, typ, description, mutability string, required, caseExact bool, extra map[string]any) map[string]any {
	a := map[string]any{
		"name":        name,
		"type":        typ,
		"multiValued": false,
		"description": description,
		"required":    required,
		"mutability":  mutability,
		"returned":    "default",
		"uniqueness":  "none",
	}
	if typ == "string" || typ == "reference" {
		a["caseExact"] = caseExact
	}
	for k, v := range extra {
		a[k] = v
	}
	return a
}

func (h *Handler) schemas(groups bool) []map[string]any {
	user := map[string]any{
		"schemas":     []any{SchemaSchema},
		"id":          SchemaUser,
		"name":        "User",
		"description": "An access point account. Only the attributes listed are kept; others in a request are accepted and not stored.",
		"attributes": []any{
			schemaAttr("userName", "string",
				"The account name: the schedd record's User without @domain. Also the resource's id.",
				"immutable", true, false, map[string]any{"uniqueness": "server"}),
			schemaAttr("active", "boolean", "Whether the schedd accepts new jobs from the user (the record's Enabled).",
				"readWrite", false, false, nil),
			schemaAttr("externalId", "string", "The provisioning client's identifier, kept as _htc_ScimExternalId.",
				"readWrite", false, false, nil),
			schemaAttr("groups", "complex", "The placementd projects the account holds; read-only, absent without a placementd.",
				"readOnly", false, false, map[string]any{
					"multiValued": true,
					"subAttributes": []any{
						schemaAttr("value", "string", "The Group's id", "readOnly", false, false, nil),
						schemaAttr("display", "string", "The Group's name", "readOnly", false, false, nil),
					},
				}),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": h.url("Schemas/" + SchemaUser)},
	}
	userExt := map[string]any{
		"schemas":     []any{SchemaSchema},
		"id":          SchemaUserExtension,
		"name":        "AccessPointUser",
		"description": "HTCondor access point attributes of a user",
		"attributes": []any{
			schemaAttr("disableReason", "string", "Why the user is inactive (the record's DisableReason).",
				"readWrite", false, false, nil),
			schemaAttr("identities", "string",
				"Sign-in identities mapped to this account (_htc_SignInIdentities). An identity names one account. Left as it is when a write omits it.",
				"readWrite", false, true, map[string]any{"multiValued": true, "uniqueness": "server"}),
			schemaAttr("defaultProject", "string", "The project offered first where one is chosen; put in a token only when chosen, or when a project is required and none was chosen (_htc_DefaultProject).",
				"readWrite", false, false, nil),
			schemaAttr("levels", "string",
				"The HTCondor authorization levels minted for the account, READ and WRITE (_htc_TokenLevels); absent means both.",
				"readWrite", false, false, map[string]any{"multiValued": true, "canonicalValues": []any{"READ", "WRITE"}}),
			schemaAttr("osUser", "string",
				"The Unix account jobs run as (the record's OsUser). Written when the user is created: an account name, or \"pool\" for a generic account from the pool.",
				"immutable", false, true, nil),
			schemaAttr("access", "complex",
				"The database access groups (access:<name>) the user holds, with their expiry. Writing {\"group\": \"access:provisional\", \"expires\": ...} grants or extends provisional access; a held group left out ends. Left as it is when a write omits it.",
				"readWrite", false, false, map[string]any{
					"multiValued": true,
					"subAttributes": []any{
						schemaAttr("group", "string", "The access group", "readWrite", true, false, nil),
						schemaAttr("expires", "dateTime", "When the membership ends; absent for none (or the provisional default on a write)", "readWrite", false, false, nil),
					},
				}),
			schemaAttr("provisional", "boolean", "Whether the account holds provisional access.",
				"readOnly", false, false, nil),
			schemaAttr("created", "dateTime", "When htcondor-api created the record (_htc_CreateTime).", "readOnly", false, false, nil),
			schemaAttr("createdBy", "string", "Who created it, and how (_htc_CreatedBy): admin:<account>, lead:<project>:<account>, scim:<credential> or self.",
				"readOnly", false, false, nil),
			schemaAttr("approved", "dateTime", "When an access approval created it (_htc_ApprovedTime).", "readOnly", false, false, nil),
			schemaAttr("approvedBy", "string", "Who approved it (_htc_ApprovedBy): admin:<account> or lead:<project>:<account>.",
				"readOnly", false, false, nil),
			schemaAttr("provisionalExpires", "dateTime", "When provisional access ends (_htc_ProvisionalExpires).",
				"readOnly", false, false, nil),
			schemaAttr("aps", "complex", "Each access point's state, in multi-AP mode.", "readOnly", false, false,
				map[string]any{
					"multiValued": true,
					"subAttributes": []any{
						schemaAttr("name", "string", "The access point's schedd name", "readOnly", false, true, nil),
						schemaAttr("active", "boolean", "Enabled on that access point", "readOnly", false, false, nil),
						schemaAttr("disableReason", "string", "DisableReason on that access point", "readOnly", false, false, nil),
					},
				}),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": h.url("Schemas/" + SchemaUserExtension)},
	}
	out := []map[string]any{user, userExt}
	if !groups {
		return out
	}
	group := map[string]any{
		"schemas":     []any{SchemaSchema},
		"id":          SchemaGroup,
		"name":        "Group",
		"description": "A project. externalId is accepted and not stored.",
		"attributes": []any{
			schemaAttr("displayName", "string", "The project name; also the resource's id.",
				"immutable", true, false, map[string]any{"uniqueness": "server"}),
			schemaAttr("members", "complex", "The accounts granted the project.", "readWrite", false, false,
				map[string]any{
					"multiValued": true,
					"subAttributes": []any{
						schemaAttr("value", "string", "The User's id", "immutable", false, false, nil),
						schemaAttr("display", "string", "The User's userName", "readOnly", false, false, nil),
						schemaAttr("type", "string", "Always User", "immutable", false, false,
							map[string]any{"canonicalValues": []any{"User"}}),
					},
				}),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": h.url("Schemas/" + SchemaGroup)},
	}
	groupExt := map[string]any{
		"schemas":     []any{SchemaSchema},
		"id":          SchemaGroupExtension,
		"name":        "AccessPointGroup",
		"description": "HTCondor access point attributes of a project",
		"attributes": []any{
			schemaAttr("description", "string", "The placementd project's description.", "readWrite", false, false, nil),
			schemaAttr("created", "dateTime", "When htcondor-api created the project record (_htc_CreateTime).", "readOnly", false, false, nil),
			schemaAttr("createdBy", "string", "Who created it, and how (_htc_CreatedBy).", "readOnly", false, false, nil),
			schemaAttr("enabled", "boolean", "Whether the schedd accepts jobs naming the project.", "readWrite", false, false, nil),
			schemaAttr("disableReason", "string", "Why the project is disabled.", "readWrite", false, false, nil),
			schemaAttr("type", "string",
				"project or access, where the schedd's records serve Groups: an access group's id starts with access:, and is a database access group; anything else is a project record. Filter on it to read one type.",
				"readOnly", false, true, map[string]any{"canonicalValues": []any{"project", "access"}}),
			schemaAttr("memberDetails", "complex", "Each member's role (member or lead) and expiry, where known.",
				"readOnly", false, false, map[string]any{
					"multiValued": true,
					"subAttributes": []any{
						schemaAttr("value", "string", "The member's id", "readOnly", false, true, nil),
						schemaAttr("role", "string", "member or lead", "readOnly", false, true, nil),
						schemaAttr("expires", "dateTime", "When the membership ends; absent for none", "readOnly", false, false, nil),
					},
				}),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": h.url("Schemas/" + SchemaGroupExtension)},
	}
	return append(out, group, groupExt)
}
