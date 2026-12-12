package scimclient_test

import (
	"context"
	"fmt"

	"github.com/htcondor/golang-htcondor/webapi/scim/scimclient"
)

func ExampleQuoteFilterValue() {
	fmt.Println("externalId eq " + scimclient.QuoteFilterValue(`comanage:"1234"`))
	// Output: externalId eq "comanage:\"1234\""
}

// Find a user by the provisioning system's id, then suspend it.
func ExampleClient_FindUsers() {
	c := &scimclient.Client{BaseURL: "https://ap.example.edu/scim/v2", Token: "htca-v1-..."}
	ctx := context.Background()
	users, err := c.FindUsers(ctx, "externalId eq "+scimclient.QuoteFilterValue("comanage:1234"))
	if err != nil || len(users) != 1 {
		return
	}
	_, _ = c.SetActive(ctx, users[0].ID, false, "Account review", users[0].Version)
}
