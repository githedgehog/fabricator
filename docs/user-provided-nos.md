# User-provided NOS images

Some NOS images can't be redistributed (e.g. NVIDIA Cumulus) and some users already have their own NOS distribution.
With `--user-provided-nos` the installer doesn't include any NOS images and the user uploads them to the control node
instead.

## Install

```bash
# generate the config without bundling NOS images into the installer
hhfab init --user-provided-nos --include-cumulus ...

# build and install the control node as usual
hhfab build
```

Switches keep waiting for the NOS image until it's uploaded: the boot server asks them to retry later and checks for
missing images every 5 minutes, so a switch could take up to ~5 minutes after the upload to get it.

## Upload

On the control node, check which NOS versions the fabric uses and which of them are uploaded:

```bash
kubectl hhfab nos versions
```

```
NOS          VERSION  UPLOADED
cumulus-mlx  v5.19.0  no
```

And upload the missing ones:

```bash
kubectl hhfab nos upload cumulus-mlx v5.19.0 cumulus-linux-5.19.0-mlx-amd64.bin
```

An uploaded version can't be replaced. Uploading a version that the fabric doesn't use prints a warning: switches
only get it once it's set in the Fabricator overrides (`spec.overrides.versions.fabric.nos`).

## Delete

To remove an uploaded version, e.g. one uploaded by mistake:

```bash
kubectl hhfab nos delete cumulus-mlx v5.19.0
```

The boot server keeps its own copy of the versions the fabric uses once it has downloaded them. Deleting such a
version doesn't affect switches, and uploading a different image under the same version doesn't replace that copy.

## Upgrade

The upgrade doesn't upload NOS images either. If the new release uses a newer NOS version (and it isn't pinned in the
overrides), it shows up as not uploaded in `kubectl hhfab nos versions` until it's uploaded. Switches only get a new
NOS version when they're reinstalled.
