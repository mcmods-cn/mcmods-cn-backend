package main

import (
	"context"
	"crypto/x509"
	"log"
	"mcmods-cn-backend/internal/app"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/httpapi"
	"os"
	"time"
)

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "-object-check":
			if err := objectCheck(); err != nil {
				log.Fatal("OSS validation failed: ", httpapi.OSSFailureState(err))
			}
			return
		case "-image-check":
			if _, err := time.LoadLocation("Asia/Shanghai"); err != nil {
				log.Fatal(err)
			}
			if roots, err := x509.SystemCertPool(); err != nil || len(roots.Subjects()) == 0 {
				log.Fatal("missing trust roots")
			}
			tmp, err := os.CreateTemp("", "image-check-*")
			if err != nil {
				log.Fatal(err)
			}
			tmp.Close()
			if err = os.Remove(tmp.Name()); err != nil {
				log.Fatal(err)
			}
			return
		}
	}
	app.Run()
}

func objectCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		return err
	}
	db, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = database.VerifySchema(ctx, db); err != nil {
		return err
	}
	return httpapi.NewOSSMultipartCleanupWorker(cfg, db).ValidateBucketLifecycle(ctx)
}
