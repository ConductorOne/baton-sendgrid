package connector

import (
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
)

// The user resource type is for all user objects from the database.
var (
	teammateResourceType = &v2.ResourceType{
		Id:          "teammate",
		DisplayName: "Teammate",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
	}

	teammateInvitationResourceType = &v2.ResourceType{
		Id:          "teammate_invitation",
		DisplayName: "Teammate Invitation",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
		Annotations: annotations.New(
			&v2.SkipEntitlementsAndGrants{},
			&v2.SkipSyncAnomalyDetection{},
		),
	}

	// ssoTeammateInvitationResourceType is a creation target only: SendGrid
	// creates SSO teammates immediately through its separate SSO Teammates
	// API and has no list endpoint for them, so nothing is ever synced under
	// this type. Created SSO teammates appear under teammateResourceType with
	// is_sso set.
	ssoTeammateInvitationResourceType = &v2.ResourceType{
		Id:          "sso_teammate_invitation",
		DisplayName: "SSO Teammate Invitation",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
		Annotations: annotations.New(
			&v2.SkipEntitlementsAndGrants{},
		),
	}

	scopeResourceType = &v2.ResourceType{
		Id:          "scope",
		DisplayName: "Scope",
	}

	subuserResourceType = &v2.ResourceType{
		Id:          "subuser",
		DisplayName: "Subuser",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
	}
)
