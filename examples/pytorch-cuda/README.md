# PyTorch with CUDA in a kastl VM

Sample project: a kastl VM based on the official PyTorch CUDA image
(`pytorch/pytorch:2.15.0-cuda13.2-cudnn9-runtime`) with an NVIDIA GPU of the host passed
through (`vm.gpu: true`, see "GPU passthrough" in kastl's README).

## Use

Copy the folder out of the kastl repository; a kastl project is a Git repository of its own:

```sh
cp -r examples/pytorch-cuda ~/src/pytorch-cuda
cd ~/src/pytorch-cuda
git init -b main && git add -A && git commit -m "Initial commit"

kastl gpu list                  # a GPU that is ready for passthrough (else: sudo kastl gpu setup <address>)
kastl start                     # picks a free GPU, builds the image (~8 GB, the first time takes a
                                # while), boots, copies the repository, runs pip install and
                                # check_gpu.py
kastl exec nvidia-smi
kastl exec python train.py      # or: kastl shell, kastl zed
```

Without a GPU, set `vm.gpu: false` in `.kastl/config.yaml`: everything runs on the CPU.

`runs/` is a writable mount: checkpoints and TensorBoard logs written in the VM appear on the
host directly. TensorBoard in the VM (`tensorboard --logdir runs --bind_all`) is reachable on
the host at <http://127.0.0.1:6006>.

The VM takes 8 CPUs and 16 GB of memory. To change that on your machine only, use the local
override (`kastl config edit`), not `.kastl/config.yaml`.

## How the image fits kastl

- The PyTorch image brings the CUDA runtime, cuDNN and PyTorch, but no NVIDIA driver:
  `libcuda` and `nvidia-smi` come from kastl's read-only GPU bundle at `/usr/local/nvidia`, matching the
  kernel module kastl builds — the same split the NVIDIA Container Toolkit uses for containers.
  Never install a driver package (`nvidia-driver-*`, `libnvidia-compute-*`) in the
  Containerfile.
- kastl needs `openssh-server` and `git` in the image and a login user; the PyTorch images run as
  root, so the Containerfile adds the user `kastl`.
- `ENTRYPOINT`/`CMD` of the image are ignored: kastl's agent is PID 1 in the VM. `ENV` of the image
  (e.g. `PATH`) applies to SSH sessions and `run` commands.
- CUDA 13.x needs driver 580 or newer; kastl's pinned driver runs it.
