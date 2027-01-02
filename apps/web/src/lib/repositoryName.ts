// 保留内部空格和多语言名称；后端对主名、重命名和别名使用同一单路径段约束。
export function validRepositoryName(value: string): boolean {
  const name = value.trim();
  return (
    name !== "" && name !== "." && name !== ".." && !/[\\/]/.test(name) && !/\p{Cc}/u.test(name)
  );
}
