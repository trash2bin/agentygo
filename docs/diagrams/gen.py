#!/usr/bin/env python3
"""Regenerate every diagram: python3 docs/diagrams/gen.py.

Figures live in gen_*.py, drawing primitives in diagram.py.
"""
from gen_01_layers import main as layers
from gen_02_lifecycle import main as lifecycle
from gen_03_sessions import main as sessions

if __name__ == "__main__":
    layers()
    lifecycle()
    sessions()
