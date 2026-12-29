# Mirroring images for e2e tests and conformance tests

## Identifying Images To Mirror

Use the `e2e.test` binary from the Kubernetes release you plan to test.
Start with `KUBE_TEST_REPO` and `KUBE_TEST_REPO_LIST` unset to see the
default image references.

```console
./e2e.test --list-images | sort -u
```

This lists the binary's image catalog and exits. The list covers more than
the conformance suite. Check which registries your tests need, and leave
intentionally invalid references used by image pull failure tests alone.

## Mirroring Images

Use one of the [mirroring options](./README.md#mirroring-images) to copy
the images you need. Preserve the name, any subdirectories and the tag
under the destination prefix. For example, a source ending in
`e2e-test-images/agnhost:<tag>` maps to
`mirror.example.com/e2e-test-images/agnhost:<tag>` with the override below.

## Using Mirrored Images

For images under `registry.k8s.io/e2e-test-images`, save the following as
`repo-list.yaml`, replacing the example prefix with your own.

```yaml
promoterE2eRegistry: mirror.example.com/e2e-test-images
```

Preview the references before running the suite.

```console
./e2e.test --kube-test-repo-list=repo-list.yaml --list-images | sort -u
```

Compare the two lists. Check the mirrored names and tags, and review any
remaining registries. Other prefixes keep their defaults unless you override
their [registry keys](https://github.com/kubernetes/kubernetes/blob/v1.38.0/test/utils/image/manifest.go#L34-L44).
Check the keys for your release.

Pass `--kube-test-repo-list=repo-list.yaml` to your usual `e2e.test`
invocation, or set `KUBE_TEST_REPO_LIST` to the file path. Keep
`KUBE_TEST_REPO` unset: when set, it remaps images and takes precedence over
the repo list. Listing images does not check whether nodes can pull from the
mirror.
