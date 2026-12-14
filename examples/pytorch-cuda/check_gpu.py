"""Shows whether PyTorch sees a CUDA GPU and runs a small computation on it."""

import torch


def main() -> None:
    print(f"PyTorch {torch.__version__}, built for CUDA {torch.version.cuda}")
    if not torch.cuda.is_available():
        print("No CUDA GPU visible: running on the CPU (vm.gpu, vm.gpus in the local override).")
        device = torch.device("cpu")
    else:
        device = torch.device("cuda")
        props = torch.cuda.get_device_properties(device)
        print(f"GPU: {props.name}, {props.total_memory / 2**30:.1f} GiB, "
              f"compute capability {props.major}.{props.minor}")

    a = torch.randn(2048, 2048, device=device)
    b = torch.randn(2048, 2048, device=device)
    result = (a @ b).sum().item()
    print(f"2048x2048 matmul on {device}: ok (sum {result:.1f})")


if __name__ == "__main__":
    main()
