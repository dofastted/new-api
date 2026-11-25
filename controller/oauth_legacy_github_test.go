package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShouldCompareLegacyGitHubID(t *testing.T) {
	assert.False(t, shouldCompareLegacyGitHubID(""))
	assert.False(t, shouldCompareLegacyGitHubID("123456"))
	assert.True(t, shouldCompareLegacyGitHubID("octocat"))
	assert.True(t, shouldCompareLegacyGitHubID("user-1"))
}

func TestEmailsMatchAccount(t *testing.T) {
	assert.True(t, emailsMatchAccount("Owner@Example.com", []string{"other@example.com", "owner@example.com"}))
	assert.False(t, emailsMatchAccount("owner@example.com", []string{"other@example.com"}))
	assert.False(t, emailsMatchAccount("", []string{"owner@example.com"}))
}
