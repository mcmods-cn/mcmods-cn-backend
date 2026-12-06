package searchindex

import (
	"os"
	"testing"

	"mcmods-cn-backend/internal/config"
)

func TestMain(m *testing.M) { os.Exit(config.RunIntegrationTests(m)) }
