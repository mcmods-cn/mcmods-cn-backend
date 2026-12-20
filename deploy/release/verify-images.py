from common import arguments, verify_registry


if __name__ == "__main__":
    args, release = arguments("Validate deployment digests", images=True)
    if args.registry:
        verify_registry(release)
    print("Image pins valid", release["commit"], release["webCommit"])
