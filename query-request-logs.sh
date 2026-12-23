#!/usr/bin/env bash
# 从 New API 的近期日志中查找请求，每个输入的请求 ID 输出一行 JSON。
set -u

if (( $# < 2 )); then
    echo "用法：$0 <token> <请求ID> [请求ID ...]" >&2
    exit 2
fi

token=$1
shift
if [[ -z $token || $token == *[[:space:]]* ]]; then
    echo "token 不能为空或包含空白字符" >&2
    exit 2
fi
for request_id in "$@"; do
    if [[ -z $request_id ]]; then
        echo "请求 ID 不能为空" >&2
        exit 2
    fi
done

url='https://www.yyapi.cloud/api/log/token'
response=$(curl --disable --silent --show-error --fail --max-time 30 \
    --header @- "$url" <<< "Authorization: Bearer $token") || exit 2

jq -cs --args '
    if length != 1 then error("接口应返回一个 JSON 对象") else .[0] end
    | if .success != true then error(.message // "日志查询失败") else .data end
    | if type != "array" then error("接口返回的 data 应为数组") else . end
    | . as $logs
    | [$ARGS.positional[] as $id
       | {request_id: $id, logs: [$logs[] | select(.request_id == $id)]}] as $results
    | $results[], (if any($results[]; .logs == []) then "" | halt_error(10) else empty end)
' -- "$@" <<< "$response"

case $? in
    0) exit 0 ;;
    10) exit 1 ;;  # 至少一个请求在近期日志中没有匹配项
    *) exit 2 ;;
esac
