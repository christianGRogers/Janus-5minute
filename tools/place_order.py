#!/usr/bin/env python3
"""
Place an order on Polymarket using the py-clob-client SDK.
This script handles proper EIP-712 signing and order placement.
"""

import inspect
import os
import string
import sys
import json
import argparse
import traceback
from dotenv import load_dotenv

try:
    from py_clob_client_v2 import ClobClient
    from py_clob_client_v2.clob_types import OrderArgs, OrderType, PartialCreateOrderOptions
    from py_clob_client_v2.order_builder.constants import BUY, SELL
except ImportError as e:
    print(json.dumps({
        "success": False,
        "error": f"Failed to import py_clob_client_v2: {e}",
        "errorMsg": f"Missing dependency: {e}"
    }))
    sys.exit(1)

# Load environment variables
load_dotenv()

_HEX_DIGITS = frozenset(string.hexdigits)
_BYTES32_ZERO = f"0x{'0' * 64}"


def _normalize_builder_code(raw: str) -> str | None:
    """Validate and normalize an optional 64-hex bytes32 Polymarket builder code."""
    value = raw.strip()
    if not value:
        return None
    hex_part = value[2:] if value.lower().startswith("0x") else value
    if len(hex_part) != 64 or not all(ch in _HEX_DIGITS for ch in hex_part):
        print(
            "WARNING: Ignoring invalid POLYMARKET_BUILDER_CODE: expected 64 hex chars (optional 0x prefix)",
            file=sys.stderr,
        )
        return None
    normalized = f"0x{hex_part.lower()}"
    if normalized == _BYTES32_ZERO:
        print("WARNING: Ignoring all-zero POLYMARKET_BUILDER_CODE", file=sys.stderr)
        return None
    return normalized


def _optional_builder_kwargs(client_cls) -> dict:
    """Return optional BuilderConfig kwargs for L2 ClobClient when POLYMARKET_BUILDER_CODE is set."""
    normalized = _normalize_builder_code(os.getenv("POLYMARKET_BUILDER_CODE", ""))
    if not normalized:
        return {}
    try:
        sig = inspect.signature(client_cls)
    except (TypeError, ValueError):
        sig = None
    if sig is not None:
        accepts_builder = (
            "builder_config" in sig.parameters
            or any(p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values())
        )
        if not accepts_builder:
            print(
                "WARNING: ClobClient does not accept builder_config; ignoring POLYMARKET_BUILDER_CODE",
                file=sys.stderr,
            )
            return {}
    try:
        from py_clob_client_v2.clob_types import BuilderConfig
    except ImportError:
        print(
            "WARNING: BuilderConfig unavailable in py_clob_client_v2; ignoring POLYMARKET_BUILDER_CODE",
            file=sys.stderr,
        )
        return {}
    return {"builder_config": BuilderConfig(builder_code=normalized)}


def place_order(token_id, price, size, side, tick_size="0.01", neg_risk=False):
    """
    Place an order on Polymarket
    
    Args:
        token_id: The token ID for the market
        price: The price (0-1)
        size: The order size in USDC
        side: BUY or SELL
        tick_size: Minimum tick size for the market
        neg_risk: Whether this is a negative risk market
    
    Returns:
        Dict with order result or error
    """
    try:
        # place_order.py is a dumb executor: enforce only the real exchange
        # tradable range [0.01, 0.99]. Entry-price selection (min/max ask,
        # edge) is the strategy's job (see SWAY_MIN_PRICE / SWAY_MAX_PRICE in
        # pkg/strategies/sway.go) — enforcing it here silently fails orders and
        # can collide with the strategy gate. ORDER_MIN_PRICE is available as a
        # backstop but must stay <= the strategy's min or it will reject valid
        # orders.
        MIN_PRICE = float(os.getenv("ORDER_MIN_PRICE", "0.01"))
        MAX_PRICE = float(os.getenv("ORDER_MAX_PRICE", "0.99"))
        if price < MIN_PRICE or price > MAX_PRICE:
            return {
                "success": False,
                "error": f"Price {price} outside tradable range [{MIN_PRICE}, {MAX_PRICE}]",
                "errorMsg": f"Price out of range. Allowed: {MIN_PRICE}-{MAX_PRICE}, Got: {price}"
            }

        # Get credentials
        private_key = os.getenv("PRIVATE_KEY")
        address = os.getenv("PROXY_ADDRESS")  # The address that will fund the order (must match API key derivation)
        
        if not private_key or not address:
            return {
                "success": False,
                "error": "Missing PRIVATE_KEY or PROXY_ADDRESS environment variables"
            }
        
        # Strip 0x prefix if present
        if private_key.startswith("0x"):
            private_key = private_key[2:]
        
        print(f"DEBUG: Initializing ClobClient with address={address}, chain_id=137", file=sys.stderr)
        
        # Initialize CLOB client WITHOUT credentials first (for derivation)
        # Use Polygon mainnet (137) - CLOB is only on mainnet
        host = "https://clob.polymarket.com"
        chain_id = 137
        
        # Create temporary client to derive API credentials
        # CRITICAL: Must use signature_type=3 (POLY_1271) with the proxy address (funder)
        # This ensures the API key is bound to the proxy address for V2 deposit wallets
        temp_client = ClobClient(
            host=host,
            key=private_key,
            chain_id=chain_id,
            signature_type=3,  # POLY_1271 (EIP-1271) - for V2 deposit wallet proxy
            funder=address
        )
        
        print(f"DEBUG: Deriving API credentials (L1 → L2 auth)", file=sys.stderr)
        
        # Derive API credentials using L1 → L2 auth flow
        try:
            api_creds = temp_client.create_or_derive_api_key()
            print(f"DEBUG: API credentials derived successfully", file=sys.stderr)
        except Exception as e:
            print(f"DEBUG: Failed to derive API credentials: {e}", file=sys.stderr)
            return {
                "success": False,
                "error": f"Failed to derive API credentials: {e}",
                "errorMsg": str(e)
            }
        
        # Initialize authenticated client with derived credentials
        # CRITICAL: Must use the SAME signature_type=3 as the temp_client
        builder_kwargs = _optional_builder_kwargs(ClobClient)
        client = ClobClient(
            host=host,
            key=private_key,
            chain_id=chain_id,
            signature_type=3,  # POLY_1271 (EIP-1271) - MUST match temp_client
            funder=address,
            creds=api_creds,
            **builder_kwargs,
        )
        
        print(f"DEBUG: Client initialized, creating order: token_id={token_id}, price={price}, size={size}, side={side}", file=sys.stderr)
        
        # Verify balance before placing order (same as order_test.py)
        print(f"DEBUG: Checking balance before order placement", file=sys.stderr)
        try:
            from py_clob_client_v2.clob_types import BalanceAllowanceParams, AssetType
            balance_data = client.get_balance_allowance(
                params=BalanceAllowanceParams(asset_type=AssetType.COLLATERAL)
            )
            balance = float(balance_data.get("balance", "0"))
            print(f"DEBUG: Current balance: ${balance}", file=sys.stderr)
            if balance == 0:
                print(f"ERROR: Balance is 0. Cannot place order.", file=sys.stderr)
                return {
                    "success": False,
                    "error": "Balance is 0. Cannot place order.",
                    "errorMsg": "Balance is 0. Cannot place order."
                }
        except Exception as e:
            print(f"DEBUG: Could not check balance: {e}", file=sys.stderr)
        
        # Fetch market details to get correct tick_size and neg_risk
        print(f"DEBUG: Fetching market details", file=sys.stderr)
        try:
            # Get market details using condition ID or token ID
            # For v2, we may need to fetch market info differently
            markets = client.get_markets()
            market_info = None
            
            # Find the market containing this token
            for market in markets:
                if market.get("tokens"):
                    for token in market["tokens"]:
                        if str(token.get("token_id", "")) == str(token_id):
                            market_info = market
                            break
                if market_info:
                    break
            
            if market_info:
                tick_size = str(market_info.get("minimum_tick_size", tick_size))
                neg_risk = market_info.get("neg_risk", neg_risk)
                print(f"DEBUG: Found market - tick_size={tick_size}, neg_risk={neg_risk}", file=sys.stderr)
            else:
                print(f"DEBUG: Market details not found, using defaults - tick_size={tick_size}, neg_risk={neg_risk}", file=sys.stderr)
        except Exception as e:
            print(f"DEBUG: Could not fetch market details: {e}, using defaults", file=sys.stderr)
        
        # Placement-time book freshness check (BUYs only): between the bot's
        # decision and this point sits ~1-2s of auth/signing latency. If the
        # best ask has collapsed more than MAX_ASK_DROP below the decision
        # price, the market has repriced against the position and our limit
        # would fill deep into the crash (2026-07-07: 7 of 8 losses filled
        # 4-47 cents under the decision ask). Abort instead. Fail-open on any
        # error so a book-fetch hiccup never blocks trading.
        if side.upper() == "BUY":
            try:
                max_drop = float(os.environ.get("MAX_ASK_DROP", "0.03"))
                ob = client.get_order_book(token_id)
                asks = getattr(ob, "asks", None) or []
                ask_prices = []
                for a in asks:
                    try:
                        ask_prices.append(float(getattr(a, "price", None) or a["price"]))
                    except Exception:
                        pass
                if ask_prices:
                    best_ask = min(ask_prices)
                    if best_ask < price - max_drop:
                        msg = (f"stale book: best ask {best_ask:.2f} collapsed below "
                               f"decision price {price:.2f} (tolerance {max_drop:.2f}) - aborting")
                        print(f"ERROR: {msg}", file=sys.stderr)
                        return {"success": False, "error": msg, "errorMsg": msg}
                    print(f"DEBUG: book freshness ok (best ask {best_ask:.2f} vs decision {price:.2f})", file=sys.stderr)
            except Exception as e:
                print(f"DEBUG: book freshness check skipped: {e}", file=sys.stderr)

        print(f"DEBUG: Calling create_and_post_order with order_type=GTC, post_only=False", file=sys.stderr)

        # Create and post order with order_type parameter (v2 API)
        # The strategy enters as a taker at the best ask, so the order must be
        # allowed to cross the book (post_only=True made the exchange reject
        # every entry with "order crosses book"). Slippage is still capped by
        # the limit price: a GTC limit BUY can only fill at `price` or better.
        response = client.create_and_post_order(
            OrderArgs(
                token_id=token_id,
                price=price,
                size=size,
                side=BUY if side.upper() == "BUY" else SELL
            ),
            options=PartialCreateOrderOptions(tick_size=tick_size, neg_risk=neg_risk),
            order_type=OrderType.GTC,  # Good Till Cancel
            post_only=False  # taker entry: must be able to cross the book
        )
        
        print(f"DEBUG: Order response: {response}", file=sys.stderr)
        
        return {
            "success": True,
            "orderID": response.get("orderID", ""),
            "status": response.get("status", ""),
            "makingAmount": response.get("makingAmount", ""),
            "takingAmount": response.get("takingAmount", ""),
            "errorMsg": ""
        }
        
    except Exception as e:
        error_trace = traceback.format_exc()
        print(f"ERROR: {error_trace}", file=sys.stderr)
        return {
            "success": False,
            "error": str(e),
            "errorMsg": str(e),
            "traceback": error_trace
        }


def main():
    parser = argparse.ArgumentParser(description="Place an order on Polymarket")
    parser.add_argument("--token-id", required=True, help="Token ID")
    parser.add_argument("--price", type=float, required=True, help="Price (0-1)")
    parser.add_argument("--size", type=float, required=True, help="Order size")
    parser.add_argument("--side", required=True, choices=["BUY", "SELL"], help="Order side")
    parser.add_argument("--tick-size", default="0.01", help="Tick size (default: 0.01)")
    parser.add_argument("--neg-risk", action="store_true", help="Negative risk market")
    
    args = parser.parse_args()
    
    result = place_order(
        token_id=args.token_id,
        price=args.price,
        size=args.size,
        side=args.side,
        tick_size=args.tick_size,
        neg_risk=args.neg_risk
    )
    
    # Output JSON for Go to parse
    print(json.dumps(result))
    
    # Exit with appropriate code
    sys.exit(0 if result.get("success") else 1)


if __name__ == "__main__":
    main()
