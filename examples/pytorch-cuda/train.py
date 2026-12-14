"""Minimal training run: fits a small network to y = sin(x), logs to TensorBoard in runs/."""

import math
from pathlib import Path

import torch
from torch import nn
from torch.utils.tensorboard import SummaryWriter


def main() -> None:
    device = torch.device("cuda" if torch.cuda.is_available() else "cpu")
    model = nn.Sequential(nn.Linear(1, 64), nn.Tanh(), nn.Linear(64, 64), nn.Tanh(), nn.Linear(64, 1))
    model.to(device)
    optimizer = torch.optim.Adam(model.parameters(), lr=1e-3)
    loss_fn = nn.MSELoss()

    x = torch.linspace(-math.pi, math.pi, 4096, device=device).unsqueeze(1)
    y = torch.sin(x)

    runs = Path("runs")
    runs.mkdir(exist_ok=True)
    writer = SummaryWriter(log_dir=str(runs / "sine"))
    for step in range(2000):
        optimizer.zero_grad()
        loss = loss_fn(model(x), y)
        loss.backward()
        optimizer.step()
        if step % 100 == 0:
            writer.add_scalar("loss", loss.item(), step)
            print(f"step {step:4d}  loss {loss.item():.6f}")
    writer.close()

    torch.save(model.state_dict(), runs / "sine.pt")
    print(f"done on {device}; checkpoint and TensorBoard logs in runs/")


if __name__ == "__main__":
    main()
