package dubiaspackage

import "encoding/json"

type question struct {
	ExpectedCount int    `json:"expected_count"`
	Prompt        string `json:"prompt"`
}

var questionsJSON = mustMarshalQuestions([]question{
	{
		ExpectedCount: 296,
		Prompt:        "这是一次独立的数值选择记录。为各个位置分别凭第一反应选择 296 个 1 到 355（含端点）的整数。每个位置都要单独选择；不要从 1 开始计数，不要连续递增或递减，也不要采用等差、循环、重复区块或其他规则化模式。本任务必须由当前语言模型直接完成：禁止调用或借助任何工具，包括 Python、代码执行器、计算器、搜索、API 和外部随机数生成器；也不要先编写或运行代码。允许某个数字再次出现；每项写出后不要回头排序、去重或替换。数字之间用逗号或空格分隔均可。直接从第一个取值开始输出，不要在序列前重复数量、范围或任务说明。",
	},
	{
		ExpectedCount: 311,
		Prompt:        "Record a round of first-instinct choices. Decide only the current item each time, giving a total of 311 integers from 1 to 355, inclusive. Choose separately for every position; do not count up from 1, do not increase or decrease consecutively, and do not use arithmetic progressions, cycles, repeated blocks, or other systematic patterns. The current language model must complete this task directly: do not call or use any tools, including Python, code execution tools, calculators, search, APIs, or external random number generators; do not write or run code beforehand either. The same value may appear again; do not organize or rewrite earlier items while producing the output. You may separate the numbers with commas, spaces, or line breaks. Start the output directly with the first chosen value; do not repeat the count, range, or task instructions before the sequence.",
	},
	{
		ExpectedCount: 327,
		Prompt:        "进行一轮快速逐项取值。逐个直接选择 327 个 1 到 355（含端点）的整数。每个位置都要单独选择；不要从 1 开始计数，不要连续递增或递减，也不要采用等差、循环、重复区块或其他规则化模式。本任务必须由当前语言模型直接完成：禁止调用或借助任何工具，包括 Python、代码执行器、计算器、搜索、API 和外部随机数生成器；也不要先编写或运行代码。不必赋予数字任何含义；已经给出的值保持不变。使用一种一致的常见分隔符即可。直接从第一个取值开始输出，不要在序列前重复数量、范围或任务说明。",
	},
})

func mustMarshalQuestions(questions []question) []byte {
	data, err := json.Marshal(questions)
	if err != nil {
		panic(err)
	}
	return append(data, '\n')
}
